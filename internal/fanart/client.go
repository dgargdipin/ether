package fanart

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/flight"
	"github.com/braedonsaunders/ether/internal/httpclient"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/retryafter"
)

const (
	maxResponse = 8 << 20
	cacheCap    = 1024
	cacheTTL    = 5 * time.Minute
	cacheBytes  = 8 << 20
)

// Provider bodies and transport errors can contain credentials and are never
// returned.
var (
	ErrKeyRequired     = errors.New("Enter a Fanart.tv API key.")
	ErrUnauthorized    = errors.New("Fanart.tv rejected the API key.")
	ErrUnavailable     = errors.New("Could not connect to Fanart.tv.")
	ErrInvalidResponse = errors.New("Fanart.tv returned an invalid response.")
	ErrRateLimited     = errors.New("Fanart.tv rate limit was reached. Try again later.")
)

type Option func(*Client)

// WithBaseURL overrides the Fanart.tv API base URL (used in tests).
func WithBaseURL(baseURL string) Option {
	return func(c *Client) {
		c.transport = newTransport()
		c.transport.baseURL = strings.TrimRight(baseURL, "/")
	}
}

// WithNow overrides the clock used for cache expiry (used in tests).
func WithNow(now func() time.Time) Option {
	return func(c *Client) {
		if now != nil {
			c.now = now
		}
	}
}

type transport struct {
	baseURL  string
	http     *http.Client
	inFlight chan struct{}
	dispatch chan struct{}
	next     time.Time // guarded by dispatch
	cooldown atomic.Int64
}

var upstream = newTransport()

func newTransport() *transport {
	c := egress.Client(egress.CapMetadata, 15*time.Second)
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &transport{http: c, inFlight: make(chan struct{}, 4), dispatch: make(chan struct{}, 1)}
}

func (t *transport) pace(ctx context.Context) error {
	select {
	case t.dispatch <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-t.dispatch }()
	if t.cooldown.Load() > time.Now().Unix() {
		return ErrRateLimited
	}
	if delay := time.Until(t.next); delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if t.cooldown.Load() > time.Now().Unix() {
		return ErrRateLimited
	}
	t.next = time.Now().Add(100 * time.Millisecond)
	return nil
}

func (t *transport) get(ctx context.Context, path, key string, project bool) ([]byte, error) {
	if strings.TrimSpace(key) == "" {
		return nil, ErrKeyRequired
	}
	base := strings.TrimRight(t.baseURL, "/")
	if base == "" {
		base = EffectiveBaseURL()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
	if err != nil {
		return nil, ErrUnavailable
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", httpclient.UserAgent())
	if project {
		req.Header.Set("api-key", key)
	} else {
		req.Header.Set("client-key", key)
	}
	select {
	case t.inFlight <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-t.inFlight }()
	if err := t.pace(ctx); err != nil {
		return nil, err
	}
	res, err := t.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ErrUnavailable
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, ErrUnauthorized
	case http.StatusNotFound:
		return nil, core.ErrNotFound
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		if res.StatusCode == http.StatusServiceUnavailable && res.Header.Get("Retry-After") == "" {
			return nil, ErrUnavailable
		}
		now := time.Now()
		delay, ok := retryafter.Parse(res.Header.Get("Retry-After"), now, 0)
		if !ok {
			delay = time.Minute
		}
		until := now.Add(max(time.Second, delay)).Unix() + 1
		for old := t.cooldown.Load(); until > old && !t.cooldown.CompareAndSwap(old, until); old = t.cooldown.Load() {
		}
		return nil, ErrRateLimited
	default:
		return nil, ErrUnavailable
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxResponse+1))
	if err != nil || len(raw) > maxResponse || !json.Valid(raw) {
		return nil, ErrInvalidResponse
	}
	return raw, nil
}

type cacheEntry struct {
	data     []byte
	notFound bool
	expires  time.Time
}

type cacheKey struct {
	path       string
	credential [sha256.Size]byte
	project    bool
}

// Client fetches artwork from Fanart.tv with request coalescing and a
// bounded in-memory TTL cache.
type Client struct {
	transport *transport
	now       func() time.Time
	flight    flight.Group[cacheKey, []byte]

	mu    sync.Mutex
	cache *lru.Cache[cacheKey, cacheEntry]
}

// NewClient constructs a Fanart.tv client.
func NewClient(opts ...Option) *Client {
	c := &Client{
		transport: upstream,
		now:       time.Now,
		cache: lru.New(lru.Options[cacheKey, cacheEntry]{
			MaxEntries: cacheCap,
			MaxCost:    cacheBytes,
			Cost:       func(_ cacheKey, entry cacheEntry) int64 { return int64(len(entry.data)) },
		}),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

// Test verifies a Fanart.tv API key against /movies/603 (The Matrix).
func Test(ctx context.Context, key string, project bool) error {
	return testWith(ctx, upstream, key, project)
}

// Test verifies a Fanart.tv API key using this client's transport.
func (c *Client) Test(ctx context.Context, key string) error {
	return testWith(ctx, c.transport, key, false)
}

func testWith(ctx context.Context, t *transport, key string, project bool) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return ErrKeyRequired
	}
	raw, err := t.get(ctx, "/movies/603", key, project)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			return ErrUnavailable
		}
		return err
	}
	var movie struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(raw, &movie) != nil || strings.TrimSpace(movie.Name) == "" {
		return ErrInvalidResponse
	}
	return nil
}

func (c *Client) getCached(key cacheKey, now time.Time) (cacheEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.cache.Get(key)
	if ok && !now.Before(entry.expires) {
		c.cache.Remove(key)
		return cacheEntry{}, false
	}
	return entry, ok
}

func (c *Client) putCached(key cacheKey, entry cacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry.expires = c.now().Add(cacheTTL)
	c.cache.Add(key, entry)
}

func (c *Client) fetchJSON(ctx context.Context, path, apiKey string, project bool) ([]byte, error) {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return nil, ErrKeyRequired
	}
	key := cacheKey{path: path, credential: sha256.Sum256([]byte(apiKey)), project: project}
	if entry, ok := c.getCached(key, c.now()); ok {
		return entry.result()
	}
	return c.flight.Do(ctx, key, func(ctx context.Context) ([]byte, error) {
		if entry, ok := c.getCached(key, c.now()); ok {
			return entry.result()
		}
		raw, err := c.transport.get(ctx, path, apiKey, project)
		if err == nil || errors.Is(err, core.ErrNotFound) {
			c.putCached(key, cacheEntry{data: raw, notFound: err != nil})
		}
		return raw, err
	})
}

func (entry cacheEntry) result() ([]byte, error) {
	if entry.notFound {
		return nil, core.ErrNotFound
	}
	return entry.data, nil
}
