package blobcache

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/atomicfile"
	"github.com/braedonsaunders/ether/internal/segcache"
)

// Defaults for each plugin's saved blobs and the volume's quota ceiling.
const (
	DurableDefaultBytes       int64 = 1 << 30
	DurableDefaultFiles             = 10000
	DurableDefaultFreePercent       = 25
	// Charge a block per file when setting the file-count ceiling, including
	// on volumes that do not report a finite number of free inodes.
	durableFileBudgetBytes = 4096
)

type DurableQuota struct {
	Bytes int64 `json:"quotaBytes"`
	Files int   `json:"quotaFiles"`
}

type DurableUsage struct {
	Bytes int64 `json:"bytes"`
	Files int   `json:"files"`
	DurableQuota
}

type DurableCapacity struct {
	FreeBytes   int64 `json:"freeBytes"`
	FreePercent int   `json:"freePercent"`
	DurableQuota
}

func (c DurableCapacity) Effective(configured DurableQuota) DurableQuota {
	if configured.Bytes <= 0 {
		configured.Bytes = DurableDefaultBytes
	}
	if configured.Files <= 0 {
		configured.Files = DurableDefaultFiles
	}
	return DurableQuota{Bytes: min(configured.Bytes, c.Bytes), Files: min(configured.Files, c.Files)}
}

func (s *DurableStore) Capacity(percent int) (DurableCapacity, error) {
	if percent <= 0 {
		percent = DurableDefaultFreePercent
	}
	percent = min(percent, 100)
	out := DurableCapacity{
		FreePercent:  percent,
		DurableQuota: DurableQuota{Bytes: DurableDefaultBytes, Files: DurableDefaultFiles},
	}
	if s == nil || s.disk == nil {
		return out, ErrDiskUsageUnavailable
	}
	_, free, err := s.disk()
	if err != nil {
		return out, err
	}
	free = max(0, free)
	share := free/100*int64(percent) + free%100*int64(percent)/100
	out.FreeBytes = free
	out.Bytes = max(out.Bytes, share)
	out.Files = max(out.Files, int(min(share/durableFileBudgetBytes, int64(int(^uint(0)>>1)))))
	return out, nil
}

var ErrDiskUsageUnavailable = errors.New("blobcache: volume free space unavailable")

// DurablePolicy returns the current settings for one plugin.
type DurablePolicy func(plugin string) (configured DurableQuota, freePercent int)

// DurableRefPrefix distinguishes saved references from evictable cache refs.
const DurableRefPrefix = "durable:"

// ParseDurableRef returns the digest from a durable reference.
func ParseDurableRef(ref Ref) (string, error) {
	hash, ok := strings.CutPrefix(string(ref), DurableRefPrefix)
	if !ok {
		return "", ErrBadRef
	}
	return ParseRef("blob:" + hash)
}

// Bound both staged disk space and the number of concurrent upload requests.
const (
	stagingMaxBytes    = 512 << 20
	stagingMaxRequests = 64
)

type storedUpload struct {
	plugin, path, name, mime string
	stat                     Stat
	file                     os.FileInfo
}

type durableUsage struct {
	bytes int64
	files int
	sizes map[string]int64
}

// setSize reconciles one observed file without walking the saved namespace.
func (u *durableUsage) setSize(hash string, size int64) {
	if old, ok := u.sizes[hash]; ok {
		u.bytes -= old
		u.files--
		delete(u.sizes, hash)
	}
	if size >= 0 {
		u.sizes[hash] = size
		u.bytes += size
		u.files++
	}
}

// DurableStore keeps request-scoped uploads and plugin-owned durable blobs
// outside the library cache's eviction and TTL machinery.
type DurableStore struct {
	root   string
	disk   segcache.DiskUsageFunc
	policy DurablePolicy

	mu        sync.Mutex
	uploads   map[Ref]storedUpload
	usage     map[string]durableUsage
	reserved  int64
	unwritten int64
	active    int
}

// OpenDurableStore opens the store and discards staging files from the previous process.
func OpenDurableStore(root string, disk segcache.DiskUsageFunc, policy DurablePolicy) (*DurableStore, error) {
	// Upload files have no lifetime across process restarts.
	if err := os.RemoveAll(filepath.Join(root, "uploads")); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	return &DurableStore{
		root: root, disk: disk, policy: policy, uploads: make(map[Ref]storedUpload),
		usage: make(map[string]durableUsage),
	}, nil
}

func (s *DurableStore) pluginDir(plugin string) string {
	id := sha256.Sum256([]byte(plugin))
	return filepath.Join(s.root, "saved", hex.EncodeToString(id[:]))
}

// Upload holds the reservation and the files belonging to one adapter call.
// The upload mutex keeps Close from releasing bytes while Stage writes them.
type Upload struct {
	mu                  sync.Mutex
	closed              bool
	store               *DurableStore
	plugin              string
	remaining, reserved int64
	refs                []Ref
}

func (s *DurableStore) BeginUpload(plugin string, size int64) (*Upload, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if size < 0 || size > stagingMaxBytes-s.reserved || s.active >= stagingMaxRequests {
		return nil, ErrQuotaFull
	}
	if s.disk != nil {
		if total, free, err := s.disk(); err == nil && total > 0 &&
			size+s.unwritten > free-segcache.MinFreeBytes(total) {
			return nil, ErrQuotaFull
		}
	}
	s.reserved += size
	s.unwritten += size
	s.active++
	return &Upload{store: s, plugin: plugin, remaining: size, reserved: size}, nil
}

func (u *Upload) Stage(ctx context.Context, name, mime string, src io.Reader) (Ref, Stat, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.closed {
		return "", Stat{}, ErrClosed
	}
	dir := filepath.Join(u.store.root, "uploads")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", Stat{}, err
	}
	f, err := os.CreateTemp(dir, "upload-")
	if err != nil {
		return "", Stat{}, err
	}
	keep := false
	writer := uploadWriter{store: u.store, file: f}
	defer func() {
		if !keep {
			_ = f.Close()
			u.store.mu.Lock()
			_ = os.Remove(f.Name())
			u.store.unwritten += writer.written
			u.store.mu.Unlock()
		}
	}()
	stat, err := copyWithDigests(&writer, &boundedUploadReader{ctx: ctx, r: src, left: u.remaining})
	if err != nil {
		return "", Stat{}, err
	}
	info, err := f.Stat()
	if err != nil {
		return "", Stat{}, err
	}
	if err := f.Close(); err != nil {
		return "", Stat{}, err
	}
	var id [sha256.Size]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", Stat{}, err
	}
	ref := Ref("blob:" + hex.EncodeToString(id[:]))
	u.store.mu.Lock()
	u.store.uploads[ref] = storedUpload{
		plugin: u.plugin, path: f.Name(), name: name, mime: mime, stat: stat, file: info,
	}
	u.remaining = unwrittenBytes(u.remaining, stat.Size)
	u.store.mu.Unlock()
	u.refs = append(u.refs, ref)
	keep = true
	return ref, stat, nil
}

// Each write converts a promise into resident bytes before the next disk
// measurement. A failed Stage removes its file and restores that promise.
type uploadWriter struct {
	store   *DurableStore
	file    *os.File
	written int64
}

func (w *uploadWriter) Write(p []byte) (int, error) {
	w.store.mu.Lock()
	defer w.store.mu.Unlock()
	n, err := w.file.Write(p)
	w.written += int64(n)
	w.store.unwritten -= int64(n)
	return n, err
}

type boundedUploadReader struct {
	ctx  context.Context
	r    io.Reader
	left int64
}

func (r *boundedUploadReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.r.Read(p[:min(int64(len(p)), r.left+1)])
	r.left -= int64(n)
	if r.left < 0 {
		return 0, ErrTooLarge
	}
	return n, err
}

func (u *Upload) Close() {
	u.mu.Lock()
	defer u.mu.Unlock()
	s := u.store
	s.mu.Lock()
	defer s.mu.Unlock()
	if u.closed {
		return
	}
	u.closed = true
	for _, ref := range u.refs {
		_ = os.Remove(s.uploads[ref].path)
		delete(s.uploads, ref)
	}
	s.reserved -= u.reserved
	s.unwritten -= u.remaining
	s.active--
}

func (s *DurableStore) Open(plugin string, ref Ref) (ByteSource, error) {
	if !strings.HasPrefix(string(ref), DurableRefPrefix) {
		s.mu.Lock()
		defer s.mu.Unlock()
		u, ok := s.uploads[ref]
		if !ok || u.plugin != plugin {
			return nil, ErrNotFound
		}
		f, err := os.Open(u.path)
		if err != nil {
			return nil, err
		}
		return &stagedSource{fileSource: &fileSource{f: f, size: u.stat.Size, name: u.name, mime: u.mime}, stat: verifiedStat{u.stat, u.file}}, nil
	}
	hash, err := ParseDurableRef(ref)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(filepath.Join(s.pluginDir(plugin), hash))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	return &fileSource{f: f, size: info.Size(), name: hash, mime: "application/octet-stream"}, nil
}

// usageLocked loads accounting on first use. Named files are the source of
// truth, so a process interruption cannot leave quota counters out of sync.
func (s *DurableStore) usageLocked(plugin string) (durableUsage, error) {
	if usage, ok := s.usage[plugin]; ok {
		return usage, nil
	}
	dir := s.pluginDir(plugin)
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return durableUsage{}, err
	}
	usage := durableUsage{sizes: make(map[string]int64)}
	for _, entry := range entries {
		if _, err := ParseRef("blob:" + entry.Name()); err != nil || !entry.Type().IsRegular() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return durableUsage{}, err
		}
		usage.setSize(entry.Name(), info.Size())
	}
	s.usage[plugin] = usage
	return usage, nil
}

func (s *DurableStore) Quota(plugin string) DurableQuota {
	var configured DurableQuota
	var percent int
	if s.policy != nil {
		configured, percent = s.policy(plugin)
	}
	capacity, _ := s.Capacity(percent)
	return capacity.Effective(configured)
}

func (s *DurableStore) Usage(plugin string) (DurableUsage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	usage, err := s.usageLocked(plugin)
	if err != nil {
		return DurableUsage{}, err
	}
	return DurableUsage{Bytes: usage.bytes, Files: usage.files, DurableQuota: s.Quota(plugin)}, nil
}

// Promote hard-links a staged upload into the durable namespace and returns
// its permanent content-addressed reference. The staged reference retains its
// request lifetime, including when multiple parts have identical contents.
func (s *DurableStore) Promote(plugin string, ref Ref) (Ref, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.uploads[ref]
	if !ok || u.plugin != plugin {
		return "", ErrNotFound
	}
	out := Ref(DurableRefPrefix + u.stat.SHA256)
	dir := s.pluginDir(plugin)
	target := filepath.Join(dir, u.stat.SHA256)
	usage, err := s.usageLocked(plugin)
	if err != nil {
		return "", err
	}
	existing, err := os.Lstat(target)
	replacing := err == nil
	var previousSize int64
	if replacing {
		if !existing.Mode().IsRegular() {
			return "", errStatMismatch
		}
		previousSize = existing.Size()
		usage.setSize(u.stat.SHA256, previousSize)
		s.usage[plugin] = usage
		if previousSize == u.stat.Size {
			source, err := s.Open(plugin, out)
			if err != nil {
				return "", err
			}
			_, err = StatOwned(context.Background(), out, source, u.stat.Size)
			source.Close()
			if err == nil {
				return out, nil
			}
			if !errors.Is(err, errStatMismatch) {
				return "", err
			}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	} else {
		usage.setSize(u.stat.SHA256, -1)
		s.usage[plugin] = usage
	}
	quota := s.Quota(plugin)
	if (u.stat.Size > previousSize && u.stat.Size-previousSize > quota.Bytes-usage.bytes) ||
		(!replacing && usage.files >= quota.Files) {
		return "", ErrQuotaFull
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	f, err := os.OpenFile(u.path, os.O_RDWR, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !sameFileGeneration(u.file, info) {
		return "", errStatMismatch
	}
	if err := f.Sync(); err != nil {
		return "", err
	}
	if replacing {
		// An upload path is on the same volume. Rename a temporary link so
		// the previous saved file survives any failed replacement.
		replacement := u.path + ".replacement"
		if err := os.Link(u.path, replacement); err != nil {
			return "", err
		}
		defer os.Remove(replacement)
		if err := os.Rename(replacement, target); err != nil {
			return "", err
		}
	} else if err := os.Link(u.path, target); err != nil {
		return "", err
	}
	rememberStat(u.stat, info)
	usage.setSize(u.stat.SHA256, u.stat.Size)
	s.usage[plugin] = usage
	// The link is already committed. Keep accounting consistent even on
	// platforms or filesystems that cannot sync directory entries.
	for _, path := range []string{dir, filepath.Dir(dir), s.root, filepath.Dir(s.root)} {
		if err := atomicfile.SyncDir(path); err != nil {
			slog.Default().With("component", "blobcache").Warn("plugin storage: could not sync durable blob directory", "err", err)
			break
		}
	}
	return out, nil
}

func (s *DurableStore) Delete(plugin string, ref Ref) (bool, error) {
	hash, err := ParseDurableRef(ref)
	if err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	target := filepath.Join(s.pluginDir(plugin), hash)
	_, err = os.Stat(target)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	usage, err := s.usageLocked(plugin)
	if err != nil {
		return false, err
	}
	if err := os.Remove(target); err != nil {
		return false, err
	}
	usage.setSize(hash, -1)
	s.usage[plugin] = usage
	if err := atomicfile.SyncDir(filepath.Dir(target)); err != nil {
		slog.Default().With("component", "blobcache").Warn("plugin storage: could not sync durable blob deletion", "err", err)
	}
	return true, nil
}

func (s *DurableStore) Purge(plugin string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.usage, plugin)
	return os.RemoveAll(s.pluginDir(plugin))
}
