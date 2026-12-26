package mediux

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/httpclient"
	"golang.org/x/sync/singleflight"
)

const (
	maxResponse = 4 << 20
	maxYAML     = 1 << 20
	cacheSize   = 24 << 20
	cacheItems  = 96
)

type Client struct {
	http    *http.Client
	now     func() time.Time
	slots   chan struct{}
	reading singleflight.Group

	mu    sync.Mutex
	cache map[string]response
	size  int
	pause time.Time
}

type response struct {
	body   []byte
	tag    string
	readAt time.Time
}

// NewWithTransport lets integration fixtures replay public API responses.
// Requests still use the canonical host and the same redirect policy.
func NewWithTransport(transport http.RoundTripper) *Client {
	client := egress.Client(egress.CapMetadata, 12*time.Second)
	if transport != nil {
		client.Transport = transport
	}
	return newClient(client, time.Now)
}

func newClient(httpClient *http.Client, now func() time.Time) *Client {
	client := *httpClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{http: &client, now: now, slots: make(chan struct{}, 4), cache: make(map[string]response)}
}

func (c *Client) open(ctx context.Context, path, tag string) (*http.Response, error) {
	if !strings.HasPrefix(path, "/") || strings.ContainsAny(path, "%?#\\") || strings.Contains(path, "//") {
		return nil, ErrInput
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+APIHost+path, nil)
	if err != nil {
		return nil, err
	}
	if tag != "" {
		req.Header.Set("If-None-Match", tag)
	}
	req.Header.Set("User-Agent", httpclient.UserAgent())
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ErrUnavailable
	}
	return resp, nil
}

func (c *Client) fetch(ctx context.Context, path string, maxBytes int64) ([]byte, error) {
	return readShared(ctx, &c.reading, path, func() ([]byte, error) {
		return c.fetchResponse(ctx, path, maxBytes)
	})
}

func readShared[T any](ctx context.Context, group *singleflight.Group, path string, read func() (T, error)) (T, error) {
	var zero T
	for ctx.Err() == nil {
		reply := group.DoChan(path, func() (any, error) { return read() })
		select {
		case <-ctx.Done():
			return zero, ctx.Err()
		case result := <-reply:
			if err := ctx.Err(); err != nil {
				return zero, err
			}
			if result.Err == nil {
				return result.Val.(T), nil
			}
			// If the leader was canceled, a caller that still needs the
			// response can retry without using a canceled request.
			if !result.Shared || !errors.Is(result.Err, context.Canceled) && !errors.Is(result.Err, context.DeadlineExceeded) {
				return zero, result.Err
			}
		}
	}
	return zero, ctx.Err()
}

func (c *Client) fetchResponse(ctx context.Context, path string, maxBytes int64) ([]byte, error) {
	select {
	case c.slots <- struct{}{}:
		defer func() { <-c.slots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	c.mu.Lock()
	previous := c.cache[path]
	blocked := c.now().Before(c.pause)
	c.mu.Unlock()
	if blocked {
		return nil, ErrUnavailable
	}
	resp, err := c.open(ctx, path, previous.tag)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNotModified:
		if previous.tag == "" || previous.body == nil {
			return nil, ErrUnavailable
		}
		c.remember(path, previous.body, previous.tag, resp.Header.Values("Cache-Control"))
		return previous.body, nil
	case http.StatusNotFound, http.StatusGone:
		c.remember(path, nil, "", nil)
		return nil, ErrNotFound
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		c.backoff(resp.StatusCode, resp.Header.Get("Retry-After"))
		return nil, ErrUnavailable
	case http.StatusOK:
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
		if int64(len(body)) > maxBytes {
			return nil, ErrLimit
		}
		c.remember(path, body, resp.Header.Get("ETag"), resp.Header.Values("Cache-Control"))
		return body, nil
	default:
		return nil, ErrUnavailable
	}
}

func (c *Client) remember(path string, body []byte, tag string, cacheControl []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.size -= len(c.cache[path].body)
	delete(c.cache, path)
	if tag == "" {
		return
	}
	for _, value := range cacheControl {
		for directive := range strings.SplitSeq(value, ",") {
			if strings.EqualFold(strings.TrimSpace(directive), "no-store") {
				return
			}
		}
	}
	for c.size+len(body) > cacheSize || len(c.cache) >= cacheItems {
		var oldestPath string
		var oldestAt time.Time
		for key, entry := range c.cache {
			if oldestPath == "" || entry.readAt.Before(oldestAt) {
				oldestPath, oldestAt = key, entry.readAt
			}
		}
		c.size -= len(c.cache[oldestPath].body)
		delete(c.cache, oldestPath)
	}
	c.cache[path] = response{body: body, tag: tag, readAt: c.now()}
	c.size += len(body)
}

func (c *Client) backoff(status int, value string) {
	now := c.now()
	until := now.Add(time.Minute)
	if status == http.StatusTooManyRequests {
		until = now.Add(10 * time.Minute)
	}
	if seconds, err := strconv.ParseInt(value, 10, 32); err == nil && seconds >= 0 {
		until = now.Add(time.Duration(seconds) * time.Second)
	} else if date, err := http.ParseTime(value); err == nil {
		until = date
	}
	c.mu.Lock()
	if until.After(c.pause) {
		c.pause = until
	}
	c.mu.Unlock()
}

// RetryAt exposes the provider's cooldown so queued work can persist it across restarts.
func (c *Client) RetryAt() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pause
}

func decodeEnvelope[T any](body []byte) (T, error) {
	var envelope struct {
		Data *T `json:"data"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil || envelope.Data == nil {
		var zero T
		return zero, ErrUnavailable
	}
	return *envelope.Data, nil
}

func (c *Client) Set(ctx context.Context, ref Ref) (Set, error) {
	path, err := ref.path()
	if err != nil {
		return Set{}, err
	}
	if ref.YAML {
		body, err := c.fetch(ctx, path, maxYAML)
		if err != nil {
			return Set{}, err
		}
		set, err := ParseYAML(body)
		if err != nil {
			return Set{}, err
		}
		base := ref
		base.YAML = false
		source, err := c.Set(ctx, base)
		if err != nil {
			return Set{}, err
		}
		set.Ref, set.Header = ref, source.Header
		copyAssetDetails(set.Assets, source)
		return set, nil
	}
	body, err := c.fetch(ctx, path, maxResponse)
	if err != nil {
		return Set{}, err
	}
	data, err := decodeEnvelope[entitySet](body)
	if err != nil {
		return Set{}, err
	}
	remaining := MaxAssets
	return data.set(ref, &remaining)
}

// List reads the title's complete upstream summary list. Filtering and paging
// happen locally because this public route has no query parameters.
func (c *Client) List(ctx context.Context, kind Kind, providerID int64) ([]Header, error) {
	group, err := titleGroup(kind)
	if err != nil || providerID <= 0 {
		return nil, ErrInput
	}
	body, err := c.fetch(ctx, group+strconv.FormatInt(providerID, 10)+"/sets", maxResponse)
	if err != nil {
		return nil, err
	}
	return decodeEnvelope[[]Header](body)
}

func titleGroup(kind Kind) (string, error) {
	switch kind {
	case Movie:
		return "/movies/", nil
	case Show:
		return "/shows/", nil
	case Collection:
		return "/collections/", nil
	default:
		return "", ErrInput
	}
}

// ShowIDForTVDB accepts only the documented redirect from a TVDB lookup to
// a canonical show path on the same API host. The lookup's Location is never
// followed by the HTTP client.
func (c *Client) ShowIDForTVDB(ctx context.Context, id int64) (int64, error) {
	if id <= 0 {
		return 0, ErrInput
	}
	path := "/shows/tvdb/" + strconv.FormatInt(id, 10)
	return readShared(ctx, &c.reading, path, func() (int64, error) {
		return c.lookupTVDB(ctx, path)
	})
}

func (c *Client) lookupTVDB(ctx context.Context, path string) (int64, error) {
	select {
	case c.slots <- struct{}{}:
		defer func() { <-c.slots }()
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	c.mu.Lock()
	blocked := c.now().Before(c.pause)
	c.mu.Unlock()
	if blocked {
		return 0, ErrUnavailable
	}
	resp, err := c.open(ctx, path, "")
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusFound, http.StatusMovedPermanently, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		location, err := resp.Location()
		if err != nil || !exactHost(location, APIHost) {
			return 0, ErrUnavailable
		}
		path, found := strings.CutPrefix(location.Path, "/shows/")
		if !found {
			return 0, ErrUnavailable
		}
		return positiveID(path)
	case http.StatusNotFound, http.StatusGone:
		return 0, ErrNotFound
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		c.backoff(resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	return 0, ErrUnavailable
}

func exactHost(u *url.URL, host string) bool {
	return u != nil && u.Scheme == "https" && strings.EqualFold(u.Host, host) &&
		u.User == nil && u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" && u.RawPath == ""
}

var decimalID = regexp.MustCompile(`^[0-9]+$`)

func positiveID(text string) (int64, error) {
	if !decimalID.MatchString(text) {
		return 0, ErrInput
	}
	num, err := strconv.ParseInt(text, 10, 64)
	if err != nil || num < 1 {
		return 0, ErrInput
	}
	return num, nil
}

type AmbiguousError struct {
	Types []Kind
}

func (e AmbiguousError) Error() string { return "mediux: ID belongs to more than one type" }

func (c *Client) Import(ctx context.Context, input string, hint Kind) (Set, error) {
	input = strings.TrimSpace(input)
	if len(input) > maxYAML {
		return Set{}, ErrLimit
	}
	if strings.ContainsAny(input, "\r\n") || strings.HasPrefix(input, "metadata:") {
		return ParseYAML([]byte(input))
	}
	ref, err := ParseRef(input, hint)
	if err != nil {
		return Set{}, err
	}
	if ref.Kind != "" {
		return c.Set(ctx, ref)
	}
	var matches []Kind
	var first Set
	for _, kind := range []Kind{Movie, Show, Collection, Boxset} {
		ref.Kind = kind
		set, err := c.Set(ctx, ref)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return Set{}, err
		}
		if len(matches) == 0 {
			first = set
		}
		matches = append(matches, kind)
	}
	switch len(matches) {
	case 0:
		return Set{}, ErrNotFound
	case 1:
		return first, nil
	default:
		return Set{}, AmbiguousError{Types: matches}
	}
}

func ParseRef(input string, hint Kind) (Ref, error) {
	if len(input) > 512 {
		return Ref{}, ErrLimit
	}
	if id, err := positiveID(input); err == nil {
		return Ref{Kind: hint, ID: id}, nil
	}
	path := input
	if strings.Contains(input, "://") {
		parsed, err := url.Parse(input)
		if err != nil || (!exactHost(parsed, APIHost) && !exactHost(parsed, "mediux.io") && !exactHost(parsed, "www.mediux.io") && !exactHost(parsed, "mediux.pro") && !exactHost(parsed, "www.mediux.pro")) {
			return Ref{}, ErrInput
		}
		path = parsed.Path
	}
	path = strings.TrimPrefix(strings.TrimSuffix(path, "/"), "/")
	prefix, suffix, found := strings.Cut(path, "/")
	if !found {
		return Ref{}, ErrInput
	}
	rawID, yaml := strings.CutSuffix(suffix, ".yaml")
	id, err := positiveID(rawID)
	if err != nil {
		return Ref{}, err
	}
	switch prefix {
	case "movie-set", "show-set", "collection-set":
		hint = Kind(strings.TrimSuffix(prefix, "-set"))
	case "boxsets":
		hint = Boxset
	case "sets":
		if yaml {
			return Ref{}, ErrInput
		}
	default:
		return Ref{}, fmt.Errorf("%w: unsupported set path", ErrInput)
	}
	return Ref{Kind: hint, ID: id, YAML: yaml}, nil
}
