package admin

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lru"
)

type pagePreviewCache struct {
	mu      sync.Mutex
	entries *lru.Cache[[32]byte, []byte]
}

// Only live previews share a minute. Explicit past and future moments
// retain their exact schedule and availability behavior.
func pagePreviewKey(ctx context.Context, e RecommendationPages, viewer *core.User, key core.PageKey, req core.PagePreviewRequest, now time.Time) ([32]byte, bool) {
	// A named viewer needs the current app assembly. Its browsing state and
	// collection edits can change within the same minute.
	if viewer != nil && viewer.ID > 0 {
		return [32]byte{}, false
	}
	source, ok := e.(interface {
		PreviewRevision(context.Context, *core.User, time.Time) (string, error)
	})
	minute := req.At.Truncate(time.Minute)
	if !ok || !minute.Equal(now.Truncate(time.Minute)) {
		return [32]byte{}, false
	}
	req.At = minute.UTC()
	revision, err := source.PreviewRevision(ctx, viewer, req.At)
	if err != nil {
		return [32]byte{}, false
	}
	encoded, err := json.Marshal(struct {
		Page     core.PageKey
		Request  core.PagePreviewRequest
		Viewer   *core.User
		Revision string
	}{key, req, viewer, revision})
	return sha256.Sum256(encoded), err == nil
}

func (c *pagePreviewCache) get(key [32]byte) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		return nil
	}
	data, _ := c.entries.Get(key)
	return data
}

func (c *pagePreviewCache) put(key [32]byte, data []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = lru.New(lru.Options[[32]byte, []byte]{
			MaxEntries: 64,
			MaxCost:    8 << 20,
			Cost:       func(_ [32]byte, data []byte) int64 { return int64(len(data)) },
		})
	}
	c.entries.Add(key, data)
}

func writePagePreview(w http.ResponseWriter, data []byte) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(data)
}
