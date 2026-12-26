package debrid

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	debridgeConsumer      = "public"
	debridgeMaxItems      = 5000
	debridgeMaxCacheBody  = 1 << 20
	debridgeStreamTimeout = 60 * time.Second
)

type debridge struct {
	api          *accountPacer
	key          string
	opts         ProviderOptions
	streamClient *http.Client

	mu         sync.Mutex
	quotaUntil time.Time
	noUpstream bool
}

func newDebridge(key string, opts ProviderOptions) *debridge {
	streamClient := opts.HTTPClient
	if streamClient == nil {
		streamClient = newProviderAPIClient(opts.BaseURL, debridgeStreamTimeout)
	}
	return &debridge{api: opts.paces.forAccount("debridge", key, opts.Now), key: key, opts: opts.withDefaults(""), streamClient: streamClient}
}

func (p *debridge) apiAccount() *accountPacer { return p.api }

func (p *debridge) Kind() string { return "debridge" }

var errDebridgeQuota = errors.New("debridge: monthly byte cap exhausted; retry next month")
var errDebridgeNoUpstream = errors.New("debridge: configure an upstream provider on the account")

func (p *debridge) do(ctx context.Context, client *http.Client, method, endpoint string, body []byte, out any) error {
	p.mu.Lock()
	now := p.opts.Now()
	var paused error
	if endpoint == "/v1/streams" {
		if now.Before(p.quotaUntil) {
			paused = errDebridgeQuota
		} else if p.noUpstream {
			paused = errDebridgeNoUpstream
		}
	}
	p.mu.Unlock()
	if paused != nil {
		return paused
	}

	var retryDelay time.Duration
	r := apiRequest{method: method, path: endpoint, pace: p.api, retryDelay: &retryDelay}
	if body != nil {
		r.body, r.ctype = bytes.NewReader(body), "application/json"
	}
	status, data, err := call(ctx, client, p.opts.BaseURL, r, func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer "+p.key)
	})
	if status >= 200 && status < 300 && err == nil {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("debridge: invalid response from %s: %w", endpoint, err)
		}
		return nil
	}
	var failure struct {
		Code   string `json:"error"`
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(data, &failure)
	switch failure.Code {
	case "unauthenticated", "insufficient_scope", "user_disabled":
		return fmt.Errorf("debridge: %s: %w", failure.Code, ErrAuth)
	case "rate_limited":
		if retryDelay <= 0 {
			retryDelay = 30 * time.Second
		}
		return p.backoff(failure.Code, retryDelay)
	case "no_capacity", "try_again":
		return p.backoff(failure.Code, max(retryDelay, 90*time.Second))
	case "no_upstream_configured":
		p.mu.Lock()
		p.noUpstream = true
		p.mu.Unlock()
		return errDebridgeNoUpstream
	case "quota_exceeded":
		now := p.opts.Now().UTC()
		p.mu.Lock()
		p.quotaUntil = time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, time.UTC)
		p.mu.Unlock()
		return errDebridgeQuota
	case "not_cached":
		if failure.Reason != "" {
			return fmt.Errorf("debridge: %s: %w", cleanProviderDiagnostic(ctx, failure.Reason, p.key), core.ErrNotCached)
		}
		return core.ErrNotCached
	case "upstream_error":
		if failure.Reason != "" {
			return fmt.Errorf("debridge: upstream error (%s); check the upstream account", cleanProviderDiagnostic(ctx, failure.Reason, p.key))
		}
		return errors.New("debridge: upstream error; check the upstream account")
	case "invalid_request", "too_many_items", "internal":
		return fmt.Errorf("debridge: HTTP %d: %s", status, failure.Code)
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("debridge: unexpected HTTP %d from %s", status, endpoint)
}

func (p *debridge) backoff(code string, delay time.Duration) error {
	p.api.pause(delay)
	return fmt.Errorf("debridge: %s; retry in %s: %w", code, delay, &rateLimitError{retryAfter: delay})
}

type debridgeFile struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
	Link string `json:"link"`
}

type debridgeCacheResult struct {
	Item     string         `json:"item"`
	Cached   *bool          `json:"cached"`
	Degraded *bool          `json:"degraded"`
	Files    []debridgeFile `json:"files"`
}

// state reads a missing "degraded" as false: Debridge omits it when false.
// A missing "cached" is still no answer.
func (r debridgeCacheResult) state() CacheState {
	switch {
	case r.Cached == nil || r.Degraded != nil && *r.Degraded:
		return CacheUnknown
	case *r.Cached:
		return CacheCached
	default:
		return CacheNotCached
	}
}

// cacheCheck retains the request order, including duplicate items. Account
// availability callers collapse the positional answers to a map afterwards.
func (p *debridge) cacheCheck(ctx context.Context, items []string) ([]debridgeCacheResult, error) {
	const prefix = `{"consumer":"` + debridgeConsumer + `","with_files":true,"items":[`
	const suffix = `]}`
	out := make([]debridgeCacheResult, 0, len(items))
	for len(items) > 0 {
		var body bytes.Buffer
		body.WriteString(prefix)
		n := 0
		for ; n < min(len(items), debridgeMaxItems); n++ {
			item := items[n]
			item = debridgeCacheItem(item)
			encoded, _ := json.Marshal(item)
			size := body.Len() + len(encoded) + len(suffix)
			if n > 0 {
				size++
			}
			if size > debridgeMaxCacheBody {
				break
			}
			if n > 0 {
				body.WriteByte(',')
			}
			body.Write(encoded)
		}
		if n == 0 {
			return nil, errors.New("debridge: cache item exceeds the request size limit")
		}
		body.WriteString(suffix)
		var reply struct {
			Results []debridgeCacheResult `json:"results"`
		}
		if err := p.do(ctx, p.opts.HTTPClient, http.MethodPost, "/v1/cache/check", body.Bytes(), &reply); err != nil {
			return nil, err
		}
		if len(reply.Results) != n {
			return nil, errors.New("debridge: cache response count does not match the request")
		}
		for i, result := range reply.Results {
			if result.Item != debridgeCacheItem(items[i]) {
				return nil, errors.New("debridge: cache response item does not match the request")
			}
		}
		out = append(out, reply.Results...)
		items = items[n:]
	}
	return out, nil
}

func debridgeCacheItem(item string) string {
	if len(item) == 32 {
		if hash := normalizeBareHash(item); hash != "" {
			return hash
		}
	}
	return item
}

func (p *debridge) checkCachedVerdicts(ctx context.Context, items []string) (map[string]CacheVerdict, error) {
	results, err := p.cacheCheck(ctx, items)
	if err != nil {
		return nil, err
	}
	out := make(map[string]CacheVerdict, len(items))
	for i, result := range results {
		key := items[i]
		if !strings.HasPrefix(strings.ToLower(key), "magnet:") {
			key = strings.ToLower(key)
		}
		state := result.state()
		verdict := CacheVerdict{State: state, TTL: -1}
		if state == CacheCached && result.Files != nil {
			verdict.Files = debridgeFiles(result.Files, false)
		}
		previous := out[key]
		if state == CacheUnknown || previous.State == CacheCached && verdict.Files == nil {
			verdict = previous
		}
		out[key] = verdict
	}
	return out, nil
}

func (p *debridge) CheckCached(ctx context.Context, items []string) (map[string]bool, error) {
	verdicts, err := p.checkCachedVerdicts(ctx, items)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(verdicts))
	for item, v := range verdicts {
		if v.State != CacheUnknown {
			out[item] = v.State == CacheCached
		}
	}
	return out, nil
}

func debridgeFiles(raw []debridgeFile, requireLink bool) []File {
	files := make([]File, 0, len(raw))
	for _, f := range raw {
		if f.Path != "" && (!requireLink || strings.TrimSpace(f.Link) != "") {
			files = append(files, File{ID: f.Path, Path: f.Path, Size: f.Size, Link: f.Link})
		}
	}
	slices.SortStableFunc(files, func(a, b File) int { return strings.Compare(a.Path, b.Path) })
	return files
}

func (p *debridge) cachedFiles(ctx context.Context, hash string) ([]File, error) {
	results, err := p.cacheCheck(ctx, []string{hash})
	if err != nil {
		return nil, err
	}
	switch results[0].state() {
	case CacheNotCached:
		return nil, core.ErrNotCached
	case CacheCached:
		return debridgeFiles(results[0].Files, false), nil
	default:
		return nil, ErrTransient
	}
}

func (p *debridge) Find(context.Context, string) (string, error) { return "", ErrUnsupported }

// A slate is an outcome for the current request. Its URL is never returned.
type debridgeSlateError struct {
	reason string
	cause  error
}

func (e *debridgeSlateError) Error() string {
	return fmt.Sprintf("debridge: %s: %v", e.reason, e.cause)
}
func (e *debridgeSlateError) Unwrap() error { return e.cause }

func (p *debridge) streams(ctx context.Context, hash, src string) ([]File, time.Time, time.Time, bool, error) {
	if src == "" {
		src = bareMagnet(hash)
	} else if !strings.HasPrefix(strings.ToLower(src), "magnet:?") {
		src = bareMagnet(src)
	}
	if src == "" || utf8.RuneCountInString(src) > 4096 {
		return nil, time.Time{}, time.Time{}, false, errors.New("debridge: source must be a magnet of at most 4096 characters")
	}
	body, _ := json.Marshal(struct {
		Src      string `json:"src"`
		Consumer string `json:"consumer"`
	}{src, debridgeConsumer})
	if len(body) > 16<<10 {
		return nil, time.Time{}, time.Time{}, false, errors.New("debridge: streams body exceeds 16 KiB")
	}
	var reply struct {
		Files           []debridgeFile `json:"files"`
		TTLSeconds      int64          `json:"ttl_seconds"`
		Transient       bool           `json:"transient"`
		TransientReason string         `json:"transient_reason"`
		Redirectable    bool           `json:"redirectable"`
	}
	// A player may be handed these links directly only when Debridge says
	// so (redirectable) and the answer is not a slate (transient).
	ctx, cancel := context.WithTimeout(ctx, debridgeStreamTimeout)
	defer cancel()
	if err := p.do(ctx, p.streamClient, http.MethodPost, "/v1/streams", body, &reply); err != nil {
		keepAddRejected(ctx, err)
		return nil, time.Time{}, time.Time{}, false, err
	}
	if reply.Transient {
		reason := cleanProviderDiagnostic(ctx, reply.TransientReason, p.key)
		var cause error
		switch {
		case reason == "not_cached_slate":
			cause = core.ErrNotCached
		case strings.HasPrefix(reason, "provider_"):
			cause = fmt.Errorf("owner must fix the upstream account: %w", ErrAuth)
		case reason == "verify_timeout", reason == "plan_cap", reason == "stream_cap":
			cause = fmt.Errorf("busy, retry later: %w", ErrTransient)
		default:
			cause = ErrTransient
		}
		return nil, time.Time{}, time.Time{}, false, &debridgeSlateError{reason, cause}
	}
	var expires, refresh time.Time
	if reply.TTLSeconds > 0 {
		ttl := time.Duration(min(reply.TTLSeconds, int64((1<<63-1)/time.Second))) * time.Second
		expires = p.opts.Now().Add(ttl)
		refresh = shortLinkRefresh(expires, ttl)
	}
	return debridgeFiles(reply.Files, true), expires, refresh, reply.Redirectable, nil
}

func (p *debridge) Acquire(ctx context.Context, req AcquireRequest) (*Acquired, error) {
	req.provider = p
	return p.api.acquireUnderHash(ctx, req, p.acquire)
}

func (p *debridge) acquire(ctx context.Context, req AcquireRequest) (*Acquired, error) {
	ctx = withTrackerRedaction(ctx, req.Magnet)
	if req.Private && !req.privateChecked {
		var err error
		req, err = prepareAcquire(ctx, p, req, false)
		if err != nil {
			return nil, err
		}
	}
	hash := normalizeBareHash(req.InfoHash)
	// Debridge provisions an upstream stream for each request; it manages
	// the upstream items itself, so the claim names only the stream.
	att := req.claims.begin()
	files, expires, refresh, redirectable, err := p.streams(att.bind(ctx), hash, req.Magnet)
	if err != nil {
		att.fail(err)
		return nil, err
	}
	att.ack(claimAnswer{itemID: hash, itemKind: itemStream})
	if len(files) == 0 {
		return nil, fmt.Errorf("debridge: no files with stream links: %w", ErrTransient)
	}
	chosen, err := req.Choose(files)
	if err != nil {
		return nil, err
	}
	dl := DirectLink{URL: chosen.Link, Size: chosen.Size, Expires: expires, refreshAt: refresh, noCache: expires.IsZero(), redirectable: redirectable}
	chosen.Link = ""
	return &Acquired{TorrentID: hash, File: chosen, direct: &dl}, nil
}

func (p *debridge) Link(ctx context.Context, h Handle) (DirectLink, error) {
	ctx = withTrackerRedaction(ctx, h.Magnet)
	h, err := prepareHandle(h)
	if err != nil {
		return DirectLink{}, err
	}
	hash := h.InfoHash
	if hash == "" {
		hash = h.TorrentID
	}
	// Refresh provisions another stream, so it shares the same dispatch
	// guard as acquisition even though the handle already names a hash.
	var link DirectLink
	_, err = p.api.acquireUnderHash(ctx, AcquireRequest{InfoHash: hash, provider: p}, func(ctx context.Context, _ AcquireRequest) (*Acquired, error) {
		var err error
		link, err = p.refreshStream(ctx, hash, h)
		return nil, err
	})
	return link, err
}

func (p *debridge) refreshStream(ctx context.Context, hash string, h Handle) (DirectLink, error) {
	files, expires, refresh, redirectable, err := p.streams(ctx, hash, h.Magnet)
	if err != nil {
		return DirectLink{}, err
	}
	for _, f := range files {
		if f.Path == h.Path && (f.Size == h.Size || f.Size <= 0 || h.Size <= 0) {
			return DirectLink{URL: f.Link, Size: max(f.Size, h.Size), Expires: expires, refreshAt: refresh, noCache: expires.IsZero(), redirectable: redirectable}, nil
		}
	}
	return DirectLink{}, fmt.Errorf("debridge: %s: %w", h.Path, errFileMissing)
}

// Debridge manages the lifecycle of entries on its upstream accounts.
func (p *debridge) Remove(context.Context, string) error { return nil }

func (p *debridge) Account(ctx context.Context) (Account, error) {
	var reply struct {
		CustomerID string  `json:"customer_id"`
		Username   string  `json:"username"`
		ByteCap    *int64  `json:"byte_cap_per_month"`
		LimitUsed  float64 `json:"limit_used"`
		Upstreams  []struct {
			Label          string `json:"label"`
			Kind           string `json:"kind"`
			Enabled        bool   `json:"enabled"`
			Cooldown       bool   `json:"cooldown"`
			CooldownReason string `json:"cooldown_reason"`
		} `json:"byo_upstreams"`
	}
	if err := p.do(ctx, p.opts.HTTPClient, http.MethodGet, "/v1/account", nil, &reply); err != nil {
		return Account{}, err
	}
	a := Account{User: reply.Username}
	if a.User == "" {
		a.User = reply.CustomerID
	}
	var cooldowns []string
	for _, upstream := range reply.Upstreams {
		a.Premium = a.Premium || upstream.Enabled && !upstream.Cooldown
		if upstream.Cooldown {
			label := upstream.Label
			if label == "" {
				label = upstream.Kind
			}
			reason := upstream.CooldownReason
			if reason == "" {
				reason = "cooldown"
			}
			cooldowns = append(cooldowns, cleanDiagnostic(label+": "+reason, p.key))
		}
	}
	a.Warning = strings.Join(cooldowns, ", ")
	switch {
	case reply.ByteCap != nil && reply.LimitUsed >= 1:
		return a, errDebridgeQuota
	case len(reply.Upstreams) == 0:
		return a, errDebridgeNoUpstream
	case !a.Premium:
		if a.Warning != "" {
			return a, fmt.Errorf("debridge: no usable upstream accounts (%s)", a.Warning)
		}
		return a, errors.New("debridge: enable an upstream account")
	}
	p.mu.Lock()
	p.noUpstream = false
	p.mu.Unlock()
	return a, nil
}
