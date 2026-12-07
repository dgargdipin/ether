// Package cache persists the small, expensive-to-discover parts of a disc.
// It deliberately excludes authored video streams: the ordinary segment cache
// owns those bytes, while this cache owns navigation and menu render results.
package cache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/disc"
)

const (
	defaultMaxBytes = 256 << 20
	maxNavigation   = 32 << 20
	maxStill        = 16<<20 + 64 // encoded image plus its content-type line
	maxRARLayout    = 32 << 20
)

// Store is a process-safe, bounded on-disk cache. Entries are individually
// atomic. The access sequence orders entries used by this Store, and mtimes
// provide a fallback for entries left over after a restart.
type Store struct {
	dir      string
	maxBytes int64
	mu       sync.Mutex
	sequence uint64
	lastUsed map[string]uint64
}

func New(dir string, maxBytes int64) *Store {
	if maxBytes <= 0 {
		maxBytes = defaultMaxBytes
	}
	return &Store{dir: dir, maxBytes: maxBytes, lastUsed: make(map[string]uint64)}
}

func releaseKey(release string) string {
	sum := sha256.Sum256([]byte(release))
	return hex.EncodeToString(sum[:])
}

func blobKey(name string) string {
	sum := sha256.Sum256([]byte(strings.ToUpper(strings.ReplaceAll(name, "\\", "/"))))
	return hex.EncodeToString(sum[:])
}

func (s *Store) path(release, kind, name string) string {
	return filepath.Join(s.dir, releaseKey(release), kind+"-"+blobKey(name))
}

func (s *Store) Get(release, kind, name string) ([]byte, bool) {
	if s == nil || s.dir == "" || release == "" {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.path(release, kind, name)
	b, ok := s.readBounded(p, s.entryLimit(kind))
	if !ok {
		// Close before removing: Windows refuses to delete an open file.
		_ = os.Remove(p)
		delete(s.lastUsed, p)
		return nil, false
	}
	s.recordUseLocked(p)
	now := time.Now()
	_ = os.Chtimes(p, now, now)
	return b, true
}

// readBounded reads a regular, non-empty file of at most limit bytes and
// closes it before returning, so the caller may remove a rejected entry.
func (s *Store) readBounded(p string, limit int64) ([]byte, bool) {
	f, err := os.Open(p)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > limit {
		return nil, false
	}
	b, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil || int64(len(b)) != info.Size() {
		return nil, false
	}
	return b, true
}

func (s *Store) entryLimit(kind string) int64 {
	limit := s.maxBytes
	switch kind {
	case "nav":
		limit = min(limit, int64(maxNavigation))
	case "still":
		limit = min(limit, int64(maxStill))
	case "rar-layout-v1":
		limit = min(limit, int64(maxRARLayout))
	}
	return limit
}

// Delete removes one corrupt or stale blob. A miss is already the desired
// state and is therefore not an error.
func (s *Store) Delete(release, kind, name string) error {
	if s == nil || s.dir == "" || release == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.path(release, kind, name)
	err := os.Remove(p)
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		delete(s.lastUsed, p)
		return nil
	}
	return err
}

func (s *Store) Put(release, kind, name string, data []byte) error {
	if s == nil || s.dir == "" || release == "" || len(data) == 0 || int64(len(data)) > s.entryLimit(kind) {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.path(release, kind, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".disc-cache-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err = tmp.Chmod(0o600); err == nil {
		_, err = tmp.Write(data)
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmpName, p)
	}
	if err == nil {
		s.recordUseLocked(p)
		s.pruneLocked()
	}
	return err
}

func (s *Store) recordUseLocked(path string) {
	s.sequence++
	s.lastUsed[path] = s.sequence
}

type entry struct {
	path     string
	size     int64
	at       time.Time
	sequence uint64
}

func (e entry) olderThan(other entry) bool {
	// Entries with no sequence have not been used since this Store opened.
	if e.sequence != other.sequence {
		return e.sequence < other.sequence
	}
	if order := e.at.Compare(other.at); order != 0 {
		return order < 0
	}
	return e.path < other.path
}

func (s *Store) pruneLocked() {
	var entries []entry
	var total int64
	_ = filepath.WalkDir(s.dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasPrefix(d.Name(), ".disc-cache-") {
			return nil
		}
		info, err := d.Info()
		if err == nil {
			total += info.Size()
			entries = append(entries, entry{path: path, size: info.Size(), at: info.ModTime(), sequence: s.lastUsed[path]})
		}
		return nil
	})
	for total > s.maxBytes && len(entries) > 0 {
		oldest := 0
		for i := 1; i < len(entries); i++ {
			if entries[i].olderThan(entries[oldest]) {
				oldest = i
			}
		}
		victim := entries[oldest]
		if err := os.Remove(victim.path); err == nil || errors.Is(err, fs.ErrNotExist) {
			delete(s.lastUsed, victim.path)
			total -= victim.size
		}
		entries = append(entries[:oldest], entries[oldest+1:]...)
	}
}

// Wrap makes navigation reads persistent without changing media selection or
// lifetime semantics. The release identifier is hashed before it reaches disk.
func (s *Store) Wrap(media core.DiscMedia, release string) core.DiscMedia {
	if s == nil || s.dir == "" || media == nil || release == "" {
		return media
	}
	return &cachedMedia{DiscMedia: media, store: s, release: release}
}

type cachedMedia struct {
	core.DiscMedia
	store   *Store
	release string
}

func (m *cachedMedia) ReadDir(ctx context.Context, path string) ([]fs.DirEntry, error) {
	dirs, ok := m.DiscMedia.(interface {
		ReadDir(context.Context, string) ([]fs.DirEntry, error)
	})
	if !ok {
		return nil, fs.ErrNotExist
	}
	return dirs.ReadDir(ctx, path)
}

func cacheNavigation(path string) bool {
	p := strings.ToUpper(strings.ReplaceAll(path, "\\", "/"))
	base := filepath.Base(p)
	if strings.HasSuffix(base, ".IFO") || strings.HasSuffix(base, ".BUP") || strings.HasSuffix(base, ".BDJO") || strings.HasSuffix(base, ".MPLS") || strings.HasSuffix(base, ".CLPI") {
		return true
	}
	return base == "INDEX.BDMV" || base == "MOVIEOBJECT.BDMV" || base == "SOUND.BDMV"
}

func (m *cachedMedia) Open(ctx context.Context, path string) (disc.File, error) {
	if !cacheNavigation(path) {
		return m.DiscMedia.Open(ctx, path)
	}
	if data, ok := m.store.Get(m.release, "nav", path); ok {
		return newFile(path, data), nil
	}
	f, err := m.DiscMedia.Open(ctx, path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Size() < 0 || info.Size() > maxNavigation {
		return m.DiscMedia.Open(ctx, path)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxNavigation+1))
	if err != nil || int64(len(data)) != info.Size() {
		return nil, errors.Join(err, io.ErrUnexpectedEOF)
	}
	_ = m.store.Put(m.release, "nav", path, data)
	return newFile(path, data), nil
}

type memoryFile struct {
	*bytes.Reader
	name string
}

func newFile(name string, data []byte) *memoryFile {
	return &memoryFile{Reader: bytes.NewReader(data), name: filepath.Base(name)}
}

func (f *memoryFile) Close() error { return nil }
func (f *memoryFile) Stat() (fs.FileInfo, error) {
	return fileInfo{name: f.name, size: f.Size()}, nil
}

type fileInfo struct {
	name string
	size int64
}

func (f fileInfo) Name() string     { return f.name }
func (f fileInfo) Size() int64      { return f.size }
func (fileInfo) Mode() fs.FileMode  { return 0o400 }
func (fileInfo) ModTime() time.Time { return time.Time{} }
func (fileInfo) IsDir() bool        { return false }
func (fileInfo) Sys() any           { return nil }
