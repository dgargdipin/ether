package tmdb

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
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
	slot := int(binary.BigEndian.Uint32(digest[:4]) % uint32(d.slots))
	return filepath.Join(d.dir, fmt.Sprintf("%02x", slot/256), fmt.Sprintf("%02x.json.gz", slot%256))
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
	z, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		return
	}
	if _, err := z.Write(raw); err != nil {
		_ = z.Close()
		return
	}
	if err := z.Close(); err != nil {
		return
	}
	if buf.Len() > d.maxEntry {
		return
	}
	p := d.path(digest)
	if os.MkdirAll(filepath.Dir(p), 0o700) == nil {
		_ = atomicfile.Write(p, buf.Bytes(), 0o600)
	}
}
