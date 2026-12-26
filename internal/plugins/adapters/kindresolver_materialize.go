package adapters

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/archive"
	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/kindstream"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/clientlaunch"
)

func materializedKey(item core.ItemRef, release clientlaunch.ReleaseSpec) string {
	// The retry correlation ID does not change source bytes or identity.
	release.CandidateRef = ""
	release.Queue = nil
	identity, _ := json.Marshal(release)
	sum := sha256.Sum256(append([]byte(item.String()+"\x00"), identity...))
	return fmt.Sprintf("client-release:%x", sum)
}

// inspectCachedArchive opens only the requested provider-listed file. The
// original file order and season-pack selectors remain unchanged.
func (r *KindResolver) inspectCachedArchive(ctx context.Context, pluginID string, release core.Release, files []core.ReleaseFile, name string) ([]core.ReleaseFile, error) {
	i := slices.IndexFunc(files, func(file core.ReleaseFile) bool { return file.Path == name })
	if i < 0 {
		return nil, core.ErrSourceUnavailable
	}
	switch strings.ToLower(path.Ext(name)) {
	case ".zip", ".7z", ".rar":
	default:
		return nil, core.ErrSourceUnavailable
	}
	if r.mgr == nil || r.engine == nil {
		return nil, core.ErrNotAvailable
	}
	limits := r.mgr.SourceDataLimits(ctx, pluginID)
	if files[i].Size > limits.FetchBytes {
		return nil, blobcache.ErrTooLarge
	}
	release.Target = &core.ReleaseTarget{ExactFile: name, AllowNonVideo: true, MIME: "application/octet-stream"}
	source, err := r.openPreparedRelease(withoutReleaseQueueMode(ctx), release)
	if err != nil {
		return nil, err
	}
	defer source.Close()
	members, err := plugins.ListFrontendArchiveMembers(ctx, io.NewSectionReader(source, 0, source.Size()), limits)
	if err != nil {
		return nil, err
	}
	out := slices.Clone(files)
	out[i].Members = nil
	for _, member := range members {
		if !member.Unsafe && member.Size > 0 {
			out[i].Members = append(out[i].Members, core.ReleaseMember{Index: member.Index, Path: member.Name, Size: int64(member.Size)})
		}
	}
	return out, nil
}

// CachedLaunchRelease looks up only the existing library blob. It performs
// no source search, grabs or upstream opens.
func (r *KindResolver) CachedLaunchRelease(library string, item core.ItemRef, release clientlaunch.ReleaseSpec) (blobcache.Ref, bool) {
	if r == nil || r.blobs == nil || library == "" || !release.Valid() {
		return "", false
	}
	ns := r.blobs.Namespace(library, blobcache.Quota{})
	return ns.LookupKey(materializedKey(item, release))
}

// MaterializeLaunchRelease acquires one selected release and admits its
// exact payload to the existing media pool. The client ticket establishes
// item visibility before calling this method.
func (r *KindResolver) MaterializeLaunchRelease(ctx context.Context, library string, itemRef core.ItemRef, release clientlaunch.ReleaseSpec, allowQueue bool) (blobcache.Ref, error) {
	if r == nil || r.blobs == nil || !release.Valid() || library == "" {
		return "", core.ErrNotAvailable
	}
	item, libID, err := r.items.GetByRef(ctx, itemRef)
	if err != nil {
		return "", err
	}
	lib, err := r.libs.Get(ctx, libID)
	if err != nil || lib.Key != library {
		return "", core.ErrNotFound
	}
	rec, err := r.items.GetKindByLibrary(ctx, libID)
	if err != nil {
		return "", err
	}
	if err := r.mgr.AllowLaunchRelease(ctx, rec.PluginID); err != nil {
		return "", err
	}
	deps := r.kindstreamDeps(ctx, rec, lib, item, nil, nil)
	if deps.Cache == nil {
		return "", core.ErrNotAvailable
	}
	maxFetch, maxMember := deps.CacheWriteLimits()
	if release.MaxBytes > maxFetch || release.MaxBytes > maxMember {
		return "", blobcache.ErrTooLarge
	}
	ctx = core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback)
	allowQueue = allowQueue && r.allowUncachedReleaseQueue(ctx) && (release.Queue == nil || release.Queue.Limit > 0)
	source := selectedLaunchRelease(release)
	if selector := release.FileSelector; selector != nil {
		limits := r.mgr.SourceDataLimits(ctx, rec.PluginID)
		source.MaxBytes = min(maxFetch, limits.FetchBytes)
		deps.OpenReleaseSource = func(ctx context.Context, _ core.PlayableSource) (core.MediaSource, error) {
			return r.openDeferredLaunchRelease(ctx, *source.Release, selector, itemRef.String(), release.Queue, allowQueue)
		}
		return cacheSelectedLaunchRelease(ctx, deps.Cache, materializedKey(itemRef, release), release.MaxBytes, func(ctx context.Context, source kindstream.ByteSource, limit int64) (io.ReadCloser, int64, error) {
			return deferredLaunchPayload(ctx, source, selector, limits, limit)
		}, func(ctx context.Context) (kindstream.ByteSource, error) {
			return kindstream.Open(ctx, source, deps)
		})
	}
	var extract launchArchiveExtractor
	if len(release.ArchiveMemberExtensions) > 0 || release.ArchiveMemberName != "" {
		limits := r.mgr.SourceDataLimits(ctx, rec.PluginID)
		source.MaxBytes = min(maxFetch, limits.FetchBytes)
		extract = func(ctx context.Context, source kindstream.ByteSource, limit int64) (io.ReadCloser, int64, error) {
			return selectedMaterializedArchiveMember(ctx, source, release, limits, limit)
		}
	} else if release.ZIPMemberExtension != "" {
		extract = func(_ context.Context, source kindstream.ByteSource, limit int64) (io.ReadCloser, int64, error) {
			if source.Size() > limit {
				return nil, 0, blobcache.ErrTooLarge
			}
			return singleMaterializedZIPMember(source, release.ZIPMemberExtension, limit)
		}
	}
	return cacheSelectedLaunchRelease(ctx, deps.Cache, materializedKey(itemRef, release), release.MaxBytes, extract, func(ctx context.Context) (kindstream.ByteSource, error) {
		media, err := r.openSingleSource(ctx, rec, lib, item, nil, source, allowQueue, kindResolveResult{})
		if err != nil {
			return nil, err
		}
		return &materializeSource{KindMedia: media}, nil
	})
}

func (r *KindResolver) openDeferredLaunchRelease(ctx context.Context, hint core.ReleaseHint, selector *core.ReleaseFileSelector, item string, queue *clientlaunch.ReleaseQueue, allowQueue bool) (core.MediaSource, error) {
	rel, err := releaseFromHint(hint, selector.Title)
	if err != nil {
		return nil, err
	}
	rel.Target = &core.ReleaseTarget{AllowNonVideo: true, MIME: "application/octet-stream", FileSelector: selector}
	if queue != nil && queue.Limit > 0 {
		rel.ScopedQueueKey = item
		rel.ScopedQueueLimit = queue.Limit
		rel.Size = queue.Size
	}
	media, err := r.openPreparedRelease(ctx, rel)
	pending := errors.Is(err, core.ErrDownloadQueued) || errors.Is(err, core.ErrDebridAddPaced)
	if !pending && !errors.Is(err, core.ErrNoMatchingReleaseFile) && errors.Is(err, core.ErrNotCached) && allowQueue {
		media, err = r.openPreparedRelease(withReleaseQueueMode(ctx), rel)
	}
	if errors.Is(err, core.ErrDownloadQueued) || errors.Is(err, core.ErrDebridAddPaced) {
		err = preparingQueuedError(err)
	}
	return media, err
}

func deferredLaunchPayload(ctx context.Context, source kindstream.ByteSource, selector *core.ReleaseFileSelector, limits plugins.RuntimeLimits, maxBytes int64) (io.ReadCloser, int64, error) {
	section := io.NewSectionReader(source, 0, source.Size())
	switch strings.ToLower(path.Ext(source.Name())) {
	case ".zip", ".7z", ".rar":
		members, err := plugins.ListFrontendArchiveMembers(ctx, section, limits)
		if err != nil {
			return nil, 0, err
		}
		paths := make([]string, len(members))
		for i, member := range members {
			if !member.Unsafe && member.Size > 0 {
				paths[i] = member.Name
			}
		}
		i := selector.Best(paths, false)
		if i < 0 {
			return nil, 0, core.ErrNoMatchingReleaseFile
		}
		if members[i].Size > uint64(maxBytes) {
			return nil, 0, blobcache.ErrTooLarge
		}
		return plugins.OpenFrontendArchiveMember(ctx, section, members[i].Index, limits)
	default:
		if _, ok := selector.Match(source.Name(), selector.Extensions); !ok {
			return nil, 0, core.ErrNoMatchingReleaseFile
		}
		if source.Size() > maxBytes {
			return nil, 0, blobcache.ErrTooLarge
		}
		return io.NopCloser(section), source.Size(), nil
	}
}

func selectedLaunchRelease(release clientlaunch.ReleaseSpec) core.PlayableSource {
	infoHash := release.InfoHash
	if release.TorrentRef != "" {
		// Resolve indexer-owned metadata at the host. A bare hash alone
		// cannot carry the originating torrent's private-tracker policy.
		infoHash = ""
	}
	source := core.PlayableSource{
		Pattern: kindstream.PatternRelease, MIME: "application/octet-stream", MaxBytes: release.MaxBytes,
		Release: &core.ReleaseHint{
			NZBRef: release.NZBRef, TorrentRef: release.TorrentRef, InfoHash: infoHash,
			File: release.File, FileCount: release.FileCount,
		},
	}
	if release.Member != "" {
		if release.NZBRef != "" {
			source.Release.FileHint = release.Member
		} else {
			source.Container = &core.ContainerRef{Member: release.Member}
		}
	}
	return source
}

type materializeSource struct{ *frontend.KindMedia }

func (m *materializeSource) Size() int64  { return m.KindMedia.Size }
func (m *materializeSource) Name() string { return m.KindMedia.Name }
func (m *materializeSource) MIME() string { return m.KindMedia.MIME }

type launchArchiveExtractor func(context.Context, kindstream.ByteSource, int64) (io.ReadCloser, int64, error)

func cacheSelectedLaunchRelease(ctx context.Context, ns *blobcache.Namespace, key string, maxBytes int64, extract launchArchiveExtractor, open func(context.Context) (kindstream.ByteSource, error)) (blobcache.Ref, error) {
	return ns.SingleFlightPut(ctx, key, func(ctx context.Context) (blobcache.Ref, error) {
		source, err := open(ctx)
		if err != nil {
			return "", err
		}
		defer source.Close()
		size := source.Size()
		if size <= 0 || extract == nil && size > maxBytes {
			return "", blobcache.ErrTooLarge
		}
		var payload io.Reader = io.NewSectionReader(source, 0, size)
		if extract != nil {
			member, memberSize, err := extract(ctx, source, maxBytes)
			if err != nil {
				return "", err
			}
			defer member.Close()
			payload, size = member, memberSize
		}
		ref, err := ns.Put(ctx, key, payload, size)
		if err != nil && errors.Is(err, kindstream.ErrSizeLimitExceeded) {
			return "", blobcache.ErrTooLarge
		}
		return ref, err
	})
}

func selectedMaterializedArchiveMember(ctx context.Context, source kindstream.ByteSource, release clientlaunch.ReleaseSpec, limits plugins.RuntimeLimits, maxBytes int64) (io.ReadCloser, int64, error) {
	reader, size, err := plugins.SelectFrontendArchiveMember(ctx, io.NewSectionReader(source, 0, source.Size()), limits, func(member plugins.ArchiveMember) bool {
		name := member.Name
		if strings.HasPrefix(name, "__MACOSX/") || strings.HasPrefix(path.Base(name), "._") {
			return false
		}
		if release.ArchiveMemberName != "" && !strings.EqualFold(name, release.ArchiveMemberName) &&
			!strings.EqualFold(path.Base(name), release.ArchiveMemberName) {
			return false
		}
		ext := strings.ToLower(strings.TrimPrefix(path.Ext(name), "."))
		return len(release.ArchiveMemberExtensions) == 0 || slices.Contains(release.ArchiveMemberExtensions, ext)
	})
	if err == nil && size > maxBytes {
		reader.Close()
		return nil, 0, blobcache.ErrTooLarge
	}
	return reader, size, err
}

func singleMaterializedZIPMember(source kindstream.ByteSource, extension string, limit int64) (io.ReadCloser, int64, error) {
	volumes := []archive.Volume{{R: source, Size: source.Size()}}
	entries, err := archive.ReadZIPDirectory(volumes)
	if err != nil {
		return nil, 0, err
	}
	match := func(name string) bool {
		return strings.EqualFold(path.Ext(name), "."+extension) &&
			!strings.HasPrefix(name, "__MACOSX/") && !strings.HasPrefix(path.Base(name), "._")
	}
	var name string
	for _, entry := range entries {
		if entry.Dir || !match(entry.Name) {
			continue
		}
		if name != "" {
			return nil, 0, core.ErrSourceUnavailable
		}
		if entry.Size <= 0 || entry.Size > limit {
			return nil, 0, blobcache.ErrTooLarge
		}
		name = entry.Name
	}
	if name == "" {
		return nil, 0, core.ErrSourceUnavailable
	}
	reader, member, err := archive.OpenZIPMember(volumes, func(_ int, member archive.Member) bool { return member.Name == name })
	return reader, member.Size, err
}
