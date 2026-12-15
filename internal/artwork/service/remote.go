package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/flight"
	"github.com/braedonsaunders/ether/internal/frontend"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/safefetch"
)

const MaxImageBytes = 15 << 20

type RemoteImage = frontend.ArtworkRemoteImage

type RemoteCache struct {
	client *http.Client
	store  *artwork.Images
	budget int64

	mu       sync.Mutex
	items    *lru.Cache[string, *RemoteImage]
	inflight flight.Group[string, *RemoteImage]
}

func NewRemoteCache(budget int64, client *http.Client) *RemoteCache {
	if client == nil {
		client = egress.Client(egress.CapMetadata, 20*time.Second)
	}
	return &RemoteCache{
		client: (&safefetch.Guard{}).Client(client),
		budget: budget,
		items: lru.New(lru.Options[string, *RemoteImage]{MaxCost: budget, Cost: func(_ string, img *RemoteImage) int64 {
			return int64(len(img.Data))
		}}),
	}
}

// NewBackedRemoteCache delegates to the shared memory and disk image store.
func NewBackedRemoteCache(store *artwork.Images) *RemoteCache {
	return &RemoteCache{store: store}
}

func (c *RemoteCache) GetCatalogPoster(ctx context.Context, title *core.Title, path, language string, width int) ([]byte, string, error) {
	if !c.store.HasCatalogPosterVariants() {
		return nil, "", core.ErrUnsupported
	}
	return c.store.GetCatalogPoster(ctx, title, path, language, width)
}

func (c *RemoteCache) IsImmutableURL(rawURL string) bool {
	return c != nil && c.store != nil && c.store.IsImmutableURL(rawURL)
}

func (c *RemoteCache) BucketForRole(ctx context.Context, width int) int {
	if c == nil || c.store == nil {
		return width
	}
	return c.store.BucketForRole(ctx, width)
}

var ErrRemoteImageNotFound = errors.New("image not found")

func (c *RemoteCache) IsNotFound(err error) bool {
	return errors.Is(err, ErrRemoteImageNotFound) || errors.Is(err, artwork.ErrNotFound)
}

// Get returns the image at u, fetching it once for concurrent callers and
// retaining cached entries without TTL re-fetches.
func (c *RemoteCache) Get(ctx context.Context, u string, now time.Time) (*RemoteImage, error) {
	// The shared image store already caches, coalesces and revalidates these
	// reads. Keeping another copy here would outlive a title refresh.
	if c.store != nil {
		data, ct, err := c.store.GetCachedURL(ctx, u)
		if errors.Is(err, artwork.ErrNotFound) {
			return nil, ErrRemoteImageNotFound
		}
		if err != nil {
			return nil, err
		}
		return &RemoteImage{URL: u, Data: data, ContentType: ct, FetchedAt: now}, nil
	}
	c.mu.Lock()
	if img, ok := c.items.Get(u); ok {
		c.mu.Unlock()
		return img, nil
	}
	c.mu.Unlock()

	// The fetch is shared, so it must not die with the first requester.
	return c.inflight.DoDetached(ctx, u, func(ctx context.Context) (*RemoteImage, error) {
		c.mu.Lock()
		if img, ok := c.items.Get(u); ok {
			c.mu.Unlock()
			return img, nil
		}
		c.mu.Unlock()
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		img, err := c.fetch(ctx, u, now)
		if err == nil {
			c.mu.Lock()
			c.addLocked(img)
			c.mu.Unlock()
		}
		return img, err
	})
}

func (c *RemoteCache) fetch(ctx context.Context, u string, now time.Time) (*RemoteImage, error) {
	// This shared cache is keyed by URL and cannot carry request-specific grants.
	ctx = safefetch.WithTrustedOriginFor(ctx, "", u)
	ctx = safefetch.WithTrustedHosts(ctx, nil)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, ErrRemoteImageNotFound
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("image fetch %s: %s", u, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxImageBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxImageBytes {
		return nil, fmt.Errorf("image %s too large", u)
	}
	ct := resp.Header.Get("Content-Type")
	if ct == "" || !strings.HasPrefix(ct, "image/") {
		ct = http.DetectContentType(data)
	}
	return &RemoteImage{URL: u, Data: data, ContentType: ct, FetchedAt: now}, nil
}

func (c *RemoteCache) addLocked(img *RemoteImage) {
	if int64(len(img.Data)) > c.budget {
		return
	}
	c.items.Add(img.URL, img)
}

// TMDBSize picks the smallest variant at least w wide, or "original".
func TMDBSize(w int) string {
	return kitimages.TMDBSize(w)
}
