package tmdb

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/atomicfile"
)

// Disk cache bounds. Fixed-slot hashed files keep entry count and total disk
// usage strictly bounded without background sweeping or storing raw URLs (or
// api_key) on disk. A slot collision simply overwrites the older entry.
const (
	defaultDiskCacheSlots    = 2048
	defaultDiskCacheMaxEntry = 256 << 10 // 256 KiB compressed per entry; 512 MiB total
	maxDiskRecordBytes       = (32 << 20) + 4096
)

type diskCache struct {
	writeMu  sync.Mutex
	written  map[int]time.Time
	queueMu  sync.Mutex
	queued   map[[sha256.Size]byte]cacheEntry
	idle     chan struct{}
	closed   bool
	dir      string
	slots    int
	maxEntry int
}

type diskCacheRecord struct {
	Digest  [sha256.Size]byte `json:"digest"`
	ETag    string            `json:"etag,omitempty"`
	Expires time.Time         `json:"expires"`
	Body    []byte            `json:"body"`
}

func newDiskCache(dir string, slots, maxEntry int) *diskCache {
	if dir == "" {
		return nil
	}
	if slots <= 0 {
		slots = defaultDiskCacheSlots
	}
	if maxEntry <= 0 {
		maxEntry = defaultDiskCacheMaxEntry
	}
	return &diskCache{dir: dir, slots: slots, maxEntry: maxEntry}
}

func cacheDigest(sanitizedURL string) [sha256.Size]byte {
	return sha256.Sum256([]byte(sanitizedURL))
}

func (d *diskCache) path(digest [sha256.Size]byte) string {
	slot := d.slot(digest)
	return filepath.Join(d.dir, fmt.Sprintf("%02x", slot/256), fmt.Sprintf("%02x.json.gz", slot%256))
}

func (d *diskCache) slot(digest [sha256.Size]byte) int {
	return int(binary.BigEndian.Uint32(digest[:4]) % uint32(d.slots))
}

func (d *diskCache) get(digest [sha256.Size]byte) (cacheEntry, bool) {
	if d == nil {
		return cacheEntry{}, false
	}
	f, err := os.Open(d.path(digest))
	if err != nil {
		return cacheEntry{}, false
	}
	defer f.Close()

	z, err := gzip.NewReader(io.LimitReader(f, int64(d.maxEntry)+1))
	if err != nil {
		return cacheEntry{}, false
	}
	defer z.Close()

	data, err := io.ReadAll(io.LimitReader(z, maxDiskRecordBytes+1))
	if err != nil || len(data) > maxDiskRecordBytes {
		return cacheEntry{}, false
	}
	var rec diskCacheRecord
	if json.Unmarshal(data, &rec) != nil || rec.Digest != digest || len(rec.Body) == 0 {
		return cacheEntry{}, false
	}
	return cacheEntry{
		body:    rec.Body,
		etag:    rec.ETag,
		expires: rec.Expires,
	}, true
}

func (d *diskCache) remove(digest [sha256.Size]byte, body []byte) {
	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	if entry, ok := d.get(digest); ok && bytes.Equal(entry.body, body) {
		_ = os.Remove(d.path(digest))
	}
}

var diskGzipPool = sync.Pool{
	New: func() any {
		w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		return w
	},
}

func (d *diskCache) put(digest [sha256.Size]byte, e cacheEntry) {
	if d == nil || len(e.body) == 0 {
		return
	}
	rec := diskCacheRecord{
		Digest:  digest,
		ETag:    e.etag,
		Expires: e.expires,
		Body:    e.body,
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return
	}
	var buf bytes.Buffer
	z := diskGzipPool.Get().(*gzip.Writer)
	z.Reset(&buf)
	if _, err := z.Write(raw); err != nil {
		_ = z.Close()
		z.Reset(io.Discard)
		diskGzipPool.Put(z)
		return
	}
	if err := z.Close(); err != nil {
		z.Reset(io.Discard)
		diskGzipPool.Put(z)
		return
	}
	z.Reset(io.Discard)
	diskGzipPool.Put(z)
	if buf.Len() > d.maxEntry {
		return
	}
	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	slot := d.slot(digest)
	if e.expires.Before(d.written[slot]) {
		return // A newer response already filled this slot.
	}
	p := d.path(digest)
	if os.MkdirAll(filepath.Dir(p), 0o700) == nil {
		if atomicfile.Write(p, buf.Bytes(), 0o600) == nil {
			if d.written == nil {
				d.written = make(map[int]time.Time)
			}
			d.written[slot] = e.expires
		}
	}
}

// queuePut shares immutable response bytes with one lazy disk writer. The
// decoded response and memory cache are available as soon as HTTP returns.
func (d *diskCache) queuePut(digest [sha256.Size]byte, e cacheEntry) {
	const maxQueued = 16
	if len(e.body) > 1<<20 {
		return
	}
	d.queueMu.Lock()
	defer d.queueMu.Unlock()
	prior, queued := d.queued[digest]
	if d.closed || queued && e.expires.Before(prior.expires) {
		return
	}
	if d.queued == nil {
		d.queued = make(map[[sha256.Size]byte]cacheEntry)
	}
	if !queued && len(d.queued) >= maxQueued {
		var oldest [sha256.Size]byte
		var expires time.Time
		for key, prior := range d.queued {
			if expires.IsZero() || prior.expires.Before(expires) {
				oldest, expires = key, prior.expires
			}
		}
		delete(d.queued, oldest)
		slog.Warn("TMDB disk cache queue full; replaced an older write")
	}
	d.queued[digest] = e
	if d.idle == nil {
		d.idle = make(chan struct{})
		go d.drain()
	}
}

func (d *diskCache) drain() {
	for {
		d.queueMu.Lock()
		if len(d.queued) == 0 {
			d.queued = nil
			close(d.idle)
			d.idle = nil
			d.queueMu.Unlock()
			return
		}
		var digest [sha256.Size]byte
		var entry cacheEntry
		for digest, entry = range d.queued {
			delete(d.queued, digest)
			break
		}
		d.queueMu.Unlock()
		d.put(digest, entry)
	}
}

func (d *diskCache) close() {
	d.queueMu.Lock()
	d.closed = true
	idle := d.idle
	d.queueMu.Unlock()
	if idle != nil {
		<-idle
	}
}
