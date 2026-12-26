package overlays

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/datafs"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rankedstyle"
	"github.com/braedonsaunders/ether/internal/segcache"
)

const posterDiskQueueBytes = 8 << 20

// The first eight digest bytes identify the design generation. The rest
// identify the exact pixels, including source, title facts and output size.
func diskVersion(version string) string {
	digest := sha256.Sum256([]byte(version))
	return hex.EncodeToString(digest[:8])
}

var (
	rankedDiskVersion = diskVersion("ranked:" + rankedstyle.RendererVersion)
	wideDiskVersion   = diskVersion(wideCardRendererVersion)
)

func versionedPosterKey(key, version string) string {
	return version + key[len(version):]
}

type styleGeneration struct {
	source  string
	version string
}

func (c *posterCache) observeStyle(source string) {
	if c.dir == "" {
		return
	}
	if last := c.styleGeneration.Load(); last != nil && last.source == source {
		return
	}
	c.styleGeneration.Store(&styleGeneration{source: source, version: diskVersion(legacyPosterRendererVersion + "/" + studioPosterRendererVersion + "/" + statusFrameRendererVersion + ":" + source)})
}

func (c *posterCache) styledPosterKey(key string) string {
	if style := c.styleGeneration.Load(); style != nil {
		return versionedPosterKey(key, style.version)
	}
	return key
}

type diskJob struct {
	key   string
	data  []byte // nil means persist an access time
	epoch uint64
}

func (s *Service) Close() {
	s.generated.stop()
	if s.generated.diskDone != nil {
		<-s.generated.diskDone
	}
}

func (c *posterCache) runDisk(ctx context.Context) {
	defer close(c.diskDone)
	c.indexDisk(ctx)
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case job := <-c.diskQueue:
			if job.data == nil {
				c.persistTouch(job.key, job.epoch)
			} else {
				c.writeDisk(job.key, job.data, job.epoch)
				c.diskQueuedBytes.Add(-int64(len(job.data)))
			}
		}
	}
}

func (c *posterCache) publishDisk(key string, data []byte, epoch uint64) {
	if c.dir == "" || len(data) == 0 || len(data)+cacheHeaderSize > maxCachedPoster {
		return
	}
	if c.diskQueue == nil {
		c.writeDisk(key, data, epoch)
		return
	}
	size := int64(len(data))
	if c.diskQueuedBytes.Add(size) <= posterDiskQueueBytes {
		select {
		case c.diskQueue <- diskJob{key: key, data: data, epoch: epoch}:
			return
		default:
		}
	}
	c.diskQueuedBytes.Add(-size)
}

// Rebuild from directory metadata in bounded batches on the disk worker.
// While the index loads, reads can open their exact filename directly.
func (c *posterCache) indexDisk(ctx context.Context) {
	c.diskIO.Lock()
	defer c.diskIO.Unlock()
	defer c.diskRevision.Add(1)
	if err := os.MkdirAll(c.dir, 0700); err != nil {
		c.diskErrors.Add(1)
		return
	}
	root, err := c.openRoot()
	if err != nil {
		c.diskErrors.Add(1)
		return
	}
	defer root.Close()
	dir, err := root.Open(".")
	if err != nil {
		c.diskErrors.Add(1)
		return
	}
	defer dir.Close()
	var existing []diskPoster
	for ctx.Err() == nil {
		entries, err := dir.ReadDir(256)
		for _, entry := range entries {
			name := entry.Name()
			if !validCacheName(name) && !validTemporaryName(name) {
				continue
			}
			info, err := entry.Info()
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			if validTemporaryName(name) {
				c.removeInterruptedWrite(root, name, info)
				continue
			}
			existing = append(existing, diskPoster{key: strings.TrimSuffix(name, ".jpg"), size: info.Size(), touched: info.ModTime()})
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				c.diskErrors.Add(1)
				return
			}
			break
		}
	}
	if ctx.Err() != nil {
		return
	}
	sort.Slice(existing, func(i, j int) bool { return existing[i].touched.Before(existing[j].touched) })
	for _, entry := range existing {
		// Publish in small steps so requests do not wait for the whole index.
		c.diskMu.Lock()
		c.disk[entry.key] = c.diskLRU.PushFront(entry)
		c.diskBytes += entry.size
		c.diskMu.Unlock()
	}
	c.diskMu.Lock()
	c.diskReady = true
	c.diskMu.Unlock()
	if c.diskLimit > 0 {
		// Startup enforces the configured budget. The first write samples
		// volume headroom after the complete index has been published.
		c.pruneDisk(root, 0, 0, 0, "")
	}
}

// removeInterruptedWrite only receives regular files with cache-owned temp names.
func (c *posterCache) removeInterruptedWrite(root *os.Root, name string, before os.FileInfo) {
	f, err := root.OpenFile(name, os.O_RDWR, 0)
	if err != nil {
		return
	}
	defer f.Close()
	if err := datafs.TryLock(f); err != nil {
		// Keep the age guard on filesystems that do not support this lock.
		if datafs.Held(err) || time.Since(before.ModTime()) <= time.Hour {
			return
		}
	}
	opened, err := f.Stat()
	if err != nil || !os.SameFile(before, opened) {
		return
	}
	current, err := root.Lstat(name)
	if err != nil || !os.SameFile(opened, current) {
		return
	}
	if err := root.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
		c.diskErrors.Add(1)
	}
}

func (c *posterCache) touchDisk(key string) {
	if c.dir == "" {
		return
	}
	now := time.Now()
	c.diskMu.Lock()
	entry := c.disk[key]
	if entry == nil {
		c.diskMu.Unlock()
		return
	}
	c.diskLRU.MoveToFront(entry)
	poster := entry.Value.(diskPoster)
	persist := now.Sub(poster.touched) >= time.Minute
	if persist {
		poster.touched = now
		entry.Value = poster
	}
	c.diskMu.Unlock()
	if c.diskQueue != nil && persist {
		select {
		case c.diskQueue <- diskJob{key: key, epoch: c.diskEpoch.Load()}:
		default:
		}
	}
}

func (c *posterCache) persistTouch(key string, epoch uint64) {
	c.diskIO.Lock()
	defer c.diskIO.Unlock()
	if epoch != c.diskEpoch.Load() {
		return
	}
	if root, err := c.openRoot(); err == nil {
		defer root.Close()
		if info, err := root.Lstat(key + ".jpg"); err == nil && info.Mode().IsRegular() {
			now := time.Now()
			_ = root.Chtimes(key+".jpg", now, now)
		}
	}
}

// lockDiskSpace takes a fresh stat outside diskIO. If another poster
// operation changed the volume while we sampled, retry before admission.
func (c *posterCache) lockDiskSpace() (int64, bool) {
	return c.lockDiskSpaceWith(nil)
}

func (c *posterCache) lockDiskSpaceWith(usage segcache.DiskUsageFunc) (int64, bool) {
	for {
		revision := c.diskRevision.Load()
		var total, free int64
		var err error
		if usage != nil {
			total, free, err = usage()
		} else {
			total, free, err = c.diskUsage(c.dir)
		}
		if err != nil || total <= 0 {
			c.diskErrors.Add(1)
			return 0, false
		}
		c.diskIO.Lock()
		if revision == c.diskRevision.Load() {
			return min(max(free, 0), total) - segcache.MinFreeBytes(total), true
		}
		c.diskIO.Unlock()
	}
}

// TrimDiskSpace reuses write-time eviction when the volume needs the
// reserve back even though no new posters are being generated, falling back
// to the cache's own volume stat when usage is nil.
func (s *Service) TrimDiskSpace(usage segcache.DiskUsageFunc) {
	c := s.generated
	if c.dir == "" {
		return
	}
	headroom, ok := c.lockDiskSpaceWith(usage)
	if !ok {
		return
	}
	defer c.diskIO.Unlock()
	if headroom >= 0 {
		return
	}
	root, err := c.openRoot()
	if err != nil {
		c.diskErrors.Add(1)
		return
	}
	defer root.Close()
	defer c.diskRevision.Add(1)
	c.pruneDisk(root, headroom, 0, 0, "")
}

// pruneDisk runs with diskIO held. The budget credits a replacement, but
// the filesystem must fit the entire temporary file before the rename.
func (c *posterCache) pruneDisk(root *os.Root, headroom, incoming, replaced int64, keep string) bool {
	c.diskMu.Lock()
	used := c.diskBytes
	c.diskMu.Unlock()
	needed := incoming - headroom

	if c.diskLimit > 0 {
		needed = max(needed, used+incoming-replaced-c.diskLimit)
	}
	if needed <= 0 {
		return true
	}
	c.diskMu.Lock()
	var victims []diskPoster
	remaining := needed
	version := c.styleGeneration.Load()
	for _, stale := range []bool{true, false} {
		for e := c.diskLRU.Back(); e != nil && remaining > 0; e = e.Prev() {
			poster := e.Value.(diskPoster)
			obsolete := version != nil && !strings.HasPrefix(poster.key, version.version) &&
				!strings.HasPrefix(poster.key, rankedDiskVersion) && !strings.HasPrefix(poster.key, wideDiskVersion)
			if poster.key == keep || obsolete != stale {
				continue
			}
			victims = append(victims, poster)
			remaining -= poster.size
		}
	}
	c.diskMu.Unlock()
	for _, victim := range victims {
		if err := root.Remove(victim.key + ".jpg"); err != nil && !errors.Is(err, os.ErrNotExist) {
			c.diskErrors.Add(1)
			return false
		}
		c.diskMu.Lock()
		c.forgetDisk(victim.key)
		c.diskMu.Unlock()
		c.diskEvictions.Add(1)
	}
	return remaining <= 0
}

func (c *posterCache) clearDisk() {
	if c.dir == "" {
		return
	}
	c.diskEpoch.Add(1)
	c.diskIO.Lock()
	defer c.diskIO.Unlock()
	defer c.diskRevision.Add(1)
	root, err := c.openRoot()
	if err != nil {
		c.diskErrors.Add(1)
		return
	}
	defer root.Close()
	c.diskMu.Lock()
	keys := make([]string, 0, len(c.disk))
	for key := range c.disk {
		keys = append(keys, key)
	}
	c.diskMu.Unlock()
	for _, key := range keys {
		if err := root.Remove(key + ".jpg"); err != nil && !errors.Is(err, os.ErrNotExist) {
			c.diskErrors.Add(1)
			continue
		}
		c.diskMu.Lock()
		c.forgetDisk(key)
		c.diskMu.Unlock()
	}
}
