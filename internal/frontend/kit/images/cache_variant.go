package images

import (
	"context"
	"crypto/sha256"
	"sync"
	"sync/atomic"
)

type VariantCache interface {
	Variant(context.Context, []byte, string, string, func(context.Context) ([]byte, string, error)) ([]byte, string, error)
}

type cachePolicyKey struct{}
type cachePolicy struct {
	noStore atomic.Bool

	mu      sync.Mutex
	digests []*Digest // cache entries handed to this request (NoteDigest)
}

// TrackCachePolicy gives a renderer a request-local way to pass an upstream
// no-store directive through intermediate image transforms.
func TrackCachePolicy(ctx context.Context) context.Context {
	if _, ok := ctx.Value(cachePolicyKey{}).(*cachePolicy); ok {
		return ctx
	}
	return context.WithValue(ctx, cachePolicyKey{}, &cachePolicy{})
}

func MarkNoStore(ctx context.Context) {
	if policy, ok := ctx.Value(cachePolicyKey{}).(*cachePolicy); ok {
		policy.noStore.Store(true)
	}
}

func NoStore(ctx context.Context) bool {
	policy, _ := ctx.Value(cachePolicyKey{}).(*cachePolicy)
	return policy != nil && policy.noStore.Load()
}

// Digest remembers the hashes of one cache entry's bytes: the SHA-256 that
// keys variants made from them, and their ETag. A cache keeps one per entry
// and notes it on each request it hands the entry to (NoteDigest), so a warm
// request hashes nothing. The bytes must never change; cached bytes are
// already shared by concurrent requests.
type Digest struct {
	data []byte
	once sync.Once
	sum  [32]byte

	mu   sync.Mutex
	ct   string
	etag string
}

// NewDigest returns the Digest of data; nothing is hashed until asked.
func NewDigest(data []byte) *Digest { return &Digest{data: data} }

// Sum returns the SHA-256 of the bytes.
func (d *Digest) Sum() [32]byte {
	d.once.Do(func() { d.sum = sha256.Sum256(d.data) })
	return d.sum
}

// ETag returns ETag(bytes, contentType).
func (d *Digest) ETag(contentType string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.etag == "" || d.ct != contentType {
		d.ct, d.etag = contentType, ETag(d.data, contentType)
	}
	return d.etag
}

// TracksDigests reports whether NoteDigest records anything for ctx (see
// TrackCachePolicy).
func TracksDigests(ctx context.Context) bool {
	_, ok := ctx.Value(cachePolicyKey{}).(*cachePolicy)
	return ok
}

// maxNotedDigests bounds what one request remembers (and keeps alive): a
// poster request notes two or three entries; older notes fall back to hashing.
const maxNotedDigests = 8

// NoteDigest records that a cache handed d's bytes to this request.
func NoteDigest(ctx context.Context, d *Digest) {
	policy, ok := ctx.Value(cachePolicyKey{}).(*cachePolicy)
	if !ok || d == nil || len(d.data) == 0 {
		return
	}
	policy.mu.Lock()
	if len(policy.digests) == maxNotedDigests {
		policy.digests = append(policy.digests[:0], policy.digests[1:]...)
	}
	policy.digests = append(policy.digests, d)
	policy.mu.Unlock()
}

// DigestOf returns the Digest noted for exactly these bytes: the same slice
// (same first byte and length), not merely equal contents. Nil otherwise.
func DigestOf(ctx context.Context, data []byte) *Digest {
	policy, ok := ctx.Value(cachePolicyKey{}).(*cachePolicy)
	if !ok || len(data) == 0 {
		return nil
	}
	policy.mu.Lock()
	defer policy.mu.Unlock()
	for _, d := range policy.digests {
		if len(d.data) == len(data) && &d.data[0] == &data[0] {
			return d
		}
	}
	return nil
}

// SumFor returns the SHA-256 of data, from a noted Digest when a cache handed
// these bytes to the request.
func SumFor(ctx context.Context, data []byte) [32]byte {
	if d := DigestOf(ctx, data); d != nil {
		return d.Sum()
	}
	return sha256.Sum256(data)
}

// ETagFor returns ETag(data, contentType), from a noted Digest when a cache
// handed these bytes to the request.
func ETagFor(ctx context.Context, data []byte, contentType string) string {
	if d := DigestOf(ctx, data); d != nil {
		return d.ETag(contentType)
	}
	return ETag(data, contentType)
}
