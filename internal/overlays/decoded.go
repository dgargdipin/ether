package overlays

import (
	"bytes"
	"context"
	"crypto/sha256"
	"image"
	"runtime"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend/kit/images"
	"github.com/braedonsaunders/ether/internal/hoststat"
	"github.com/braedonsaunders/ether/internal/lru"
)

type decodedPoster struct {
	image   image.Image
	size    int64
	expires time.Time
}

func newDecodedCache(limit int64) *lru.Cache[[32]byte, decodedPoster] {
	return lru.New(lru.Options[[32]byte, decodedPoster]{
		MaxCost: limit,
		Cost:    func(_ [32]byte, value decodedPoster) int64 { return value.size },
	})
}

// decodeSource shares recently decoded artwork across design and size changes.
// Only immutable JPEG bases are retained. Other formats use their ordinary
// decoder and never occupy the decoded-image budget.
func (c *posterCache) decodeSource(ctx context.Context, data []byte) (image.Image, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := c.lifetime.Err(); err != nil {
		return nil, err
	}
	decode := func() (image.Image, error) {
		img, _, err := image.Decode(bytes.NewReader(data))
		return img, err
	}
	if c.decodedLimit <= 0 || images.NoStore(ctx) || len(data) < 2 || data[0] != 0xff || data[1] != 0xd8 {
		return decode()
	}
	key := sha256.Sum256(data)
	c.mu.Lock()
	cached, ok := c.decoded.Get(key)
	c.mu.Unlock()
	if ok && time.Now().Before(cached.expires) {
		return cached.image, nil
	}
	results := c.decoding.DoChan(string(key[:]), func() (any, error) {
		c.mu.Lock()
		now := time.Now()
		if cached, ok := c.decoded.Get(key); ok && now.Before(cached.expires) {
			c.mu.Unlock()
			return cached.image, nil
		}
		c.mu.Unlock()
		if err := c.lifetime.Err(); err != nil {
			return nil, err
		}
		// DoChan runs on a separate worker, so apply playback priority there.
		if c.playbackBusy != nil && c.playbackBusy() {
			runtime.LockOSThread()
			hoststat.LowerWorkerPriority()
		}
		img, err := decode()
		if err != nil {
			return nil, err
		}
		if err := c.lifetime.Err(); err != nil {
			return nil, err
		}
		if ycbcr, ok := img.(*image.YCbCr); ok {
			size := int64(len(ycbcr.Y) + len(ycbcr.Cb) + len(ycbcr.Cr))
			if size <= c.decodedLimit {
				c.mu.Lock()
				c.decoded.RemoveFunc(func(_ [32]byte, value decodedPoster) bool {
					return !now.Before(value.expires)
				})
				c.decoded.Add(key, decodedPoster{image: img, size: size, expires: now.Add(20 * time.Second)})
				c.mu.Unlock()
			}
		}
		return img, nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.lifetime.Done():
		return nil, c.lifetime.Err()
	case result := <-results:
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := c.lifetime.Err(); err != nil {
			return nil, err
		}
		if result.Err != nil {
			return nil, result.Err
		}
		return result.Val.(image.Image), nil
	}
}
