package debrid

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/safefetch"
)

// EasyDebrid's account API serves cached sources without creating account
// torrents. It has no queue, account inventory, or item removal endpoint.
// https://easydebrid.com/apidoc/index.html
const (
	easyDebridBase          = "https://easydebrid.com/api/v1"
	easyDebridUser          = "/user/details"
	easyDebridLookup        = "/link/lookup"
	easyDebridLookupDetails = "/link/lookupdetails"
	easyDebridGenerate      = "/link/generate"
	cachedDebridLinkTTL     = 5 * time.Minute // local reuse limit for a link without a documented lifetime
)

type easyDebrid struct {
	api  *accountPacer
	key  string
	opts ProviderOptions
}

func newEasyDebrid(key string, opts ProviderOptions) *easyDebrid {
	opts = opts.withDefaults(easyDebridBase)
	return &easyDebrid{api: opts.paces.forAccount(config.DebridEasyDebrid, key, opts.Now), key: key, opts: opts}
}

func (p *easyDebrid) Kind() string              { return config.DebridEasyDebrid }
func (p *easyDebrid) apiAccount() *accountPacer { return p.api }

func (p *easyDebrid) supportsBackgroundCacheOnly() bool { return true }

func (p *easyDebrid) do(ctx context.Context, endpoint string, body, out any) error {
	return readDebridJSON(ctx, p.api, p.opts, p.key, endpoint, body, out)
}

// Both cached-link APIs use fixed HTTPS origins, bearer JSON requests, and
// explicit, complete lookups before learning a miss.
func readDebridJSON(ctx context.Context, pace *accountPacer, opts ProviderOptions, key, endpoint string, body, out any) (retErr error) {
	defer scrubProviderError(ctx, &retErr, key)
	r := apiRequest{method: http.MethodGet, path: endpoint, maxResponseBytes: 4 << 20}
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r.method, r.body, r.ctype = http.MethodPost, bytes.NewReader(data), "application/json"
	}
	_, err := pacedCall(ctx, pace, r, false, func(ctx context.Context, r apiRequest) (struct{}, error) {
		status, data, err := call(ctx, opts.HTTPClient, opts.BaseURL, r, func(req *http.Request) {
			req.Header.Set("Authorization", "Bearer "+key)
		})
		if err != nil {
			return struct{}{}, err
		}
		switch status {
		case http.StatusOK:
			return struct{}{}, decodeJSON(pace.kind, data, out)
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusUnavailableForLegalReasons:
			return struct{}{}, statusError(pace.kind, status, "")
		default:
			if status >= 500 {
				return struct{}{}, statusError(pace.kind, status, "")
			}
			// Only a complete lookup with an explicit false proves a miss.
			return struct{}{}, fmt.Errorf("%s: HTTP %d from %s: %w", pace.kind, status, endpoint, ErrTransient)
		}
	})
	return err
}

type easyDebridLookupRequest struct {
	URLs []string `json:"urls"`
}

func validLookupHashes(hashes []string) []string {
	out := make([]string, 0, len(hashes))
	seen := make(map[string]bool, len(hashes))
	for _, raw := range hashes {
		hash := strings.ToLower(strings.TrimSpace(raw))
		if !seen[hash] && bareMagnet(hash) != "" {
			seen[hash] = true
			out = append(out, hash)
		}
	}
	return out
}

func easyDebridLookupBody(hashes []string) easyDebridLookupRequest {
	urls := make([]string, len(hashes))
	for i, hash := range hashes {
		urls[i] = bareMagnet(hash)
	}
	return easyDebridLookupRequest{URLs: urls}
}

func (p *easyDebrid) CheckCached(ctx context.Context, hashes []string) (map[string]bool, error) {
	out := make(map[string]bool, len(hashes))
	// Ether bounds requests because the provider publishes no batch limit.
	for batch := range slices.Chunk(validLookupHashes(hashes), 100) {
		var reply struct {
			Cached []*bool `json:"cached"`
		}
		if err := p.do(ctx, easyDebridLookup, easyDebridLookupBody(batch), &reply); err != nil {
			return nil, err
		}
		if len(reply.Cached) != len(batch) {
			return nil, fmt.Errorf("easydebrid: cache response count does not match request: %w", ErrTransient)
		}
		recordPositionalCache(out, batch, func(i int) *bool { return reply.Cached[i] })
	}
	return out, nil
}

func (p *easyDebrid) checkCachedFiles(ctx context.Context, hashes []string) (map[string]CacheVerdict, error) {
	out := make(map[string]CacheVerdict, len(hashes))
	for batch := range slices.Chunk(validLookupHashes(hashes), 20) {
		var reply struct {
			Result []struct {
				Cached *bool `json:"cached"`
				Files  []struct {
					Name   string `json:"name"`
					Folder string `json:"folder"`
					Size   *int64 `json:"size"`
				} `json:"files"`
			} `json:"result"`
		}
		if err := p.do(ctx, easyDebridLookupDetails, easyDebridLookupBody(batch), &reply); err != nil {
			return nil, err
		}
		if len(reply.Result) != len(batch) {
			return nil, fmt.Errorf("easydebrid: file list count does not match request: %w", ErrTransient)
		}
		for i, row := range reply.Result {
			if row.Cached == nil {
				continue
			}
			v := CacheVerdict{State: CacheNotCached, TTL: -1}
			if *row.Cached {
				v.State = CacheCached
				seen := make(map[string]bool, len(row.Files))
				for _, raw := range row.Files {
					path := raw.Name
					if raw.Folder != "" {
						path = raw.Folder + "/" + raw.Name
					}
					if strings.Contains(raw.Name, "/") || !validDebridFilePath(path) || raw.Size == nil || *raw.Size < 0 || seen[path] {
						// Preserve the verdict but discard the entire list: dropping
						// a row would shift the advertised file indexes.
						v.Files = nil
						break
					}
					seen[path] = true
					v.Files = append(v.Files, File{ID: path, Path: path, Size: *raw.Size})
				}
			}
			out[batch[i]] = v
		}
	}
	return out, nil
}

func validDebridFilePath(path string) bool {
	if strings.ContainsAny(path, "\\\x00\r\n") {
		return false
	}
	for part := range strings.SplitSeq(path, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func (p *easyDebrid) cachedFiles(ctx context.Context, hash string) ([]File, error) {
	hash = strings.ToLower(strings.TrimSpace(hash))
	if bareMagnet(hash) == "" {
		return nil, fmt.Errorf("easydebrid: invalid v1 info hash: %w", ErrTransient)
	}
	verdicts, err := p.checkCachedFiles(ctx, []string{hash})
	if err != nil {
		return nil, err
	}
	v := verdicts[hash]
	if v.State == CacheNotCached {
		return nil, core.ErrNotCached
	}
	if len(v.Files) == 0 {
		return nil, fmt.Errorf("easydebrid: no complete cached file list: %w", ErrTransient)
	}
	return v.Files, nil
}

func (p *easyDebrid) Find(context.Context, string) (string, error) { return "", ErrUnsupported }
func (p *easyDebrid) Remove(context.Context, string) error         { return ErrUnsupported }

func (p *easyDebrid) Acquire(ctx context.Context, req AcquireRequest) (*Acquired, error) {
	files, err := p.cachedFiles(ctx, req.InfoHash)
	if err != nil {
		return nil, wrapPrivateNotCached(req.Private, err)
	}
	chosen, err := req.Choose(files)
	if err != nil {
		return nil, cachedPlaybackSelectionError(err)
	}
	link, err := p.Link(ctx, Handle{InfoHash: req.InfoHash, Path: chosen.Path, Size: chosen.Size})
	if err != nil {
		return nil, err
	}
	return &Acquired{File: chosen, direct: &link}, nil
}

func (p *easyDebrid) Link(ctx context.Context, h Handle) (DirectLink, error) {
	magnet := bareMagnet(h.InfoHash)
	if magnet == "" {
		return DirectLink{}, fmt.Errorf("easydebrid: invalid v1 info hash: %w", ErrTransient)
	}
	request := struct {
		URL string `json:"url"`
	}{URL: magnet}
	var reply struct {
		Files []struct {
			Name      string   `json:"filename"`
			Directory []string `json:"directory"`
			Size      int64    `json:"size"`
			URL       string   `json:"url"`
		} `json:"files"`
	}
	if err := p.do(ctx, easyDebridGenerate, request, &reply); err != nil {
		return DirectLink{}, err
	}
	var link DirectLink
	for _, f := range reply.Files {
		parts := append(slices.Clone(f.Directory), f.Name)
		if slices.ContainsFunc(parts, func(part string) bool {
			return strings.Contains(part, "/") || !validDebridFilePath(part)
		}) || strings.Join(parts, "/") != h.Path {
			continue
		}
		if link.URL != "" || f.Size <= 0 || f.Size != h.Size {
			return DirectLink{}, fmt.Errorf("easydebrid: ambiguous or changed file: %w", ErrTransient)
		}
		u, err := url.Parse(f.URL)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
			return DirectLink{}, fmt.Errorf("easydebrid: invalid stream URL: %w", ErrTransient)
		}
		if ip, err := netip.ParseAddr(u.Hostname()); err == nil && !safefetch.IsPublicIP(ip) {
			return DirectLink{}, fmt.Errorf("easydebrid: non-public stream URL: %w", ErrTransient)
		}
		if err := guardProviderURL(p.key, f.URL, true); err != nil {
			return DirectLink{}, err
		}
		link = DirectLink{URL: f.URL, Size: f.Size, Expires: p.opts.Now().Add(cachedDebridLinkTTL)}
		link.refreshAt = shortLinkRefresh(link.Expires, cachedDebridLinkTTL)
	}
	if link.URL == "" {
		return DirectLink{}, fmt.Errorf("easydebrid: no link for the selected file: %w", ErrTransient)
	}
	return link, nil
}

func cachedPlaybackSelectionError(err error) error {
	if errors.Is(err, core.ErrReleaseRejected) || errors.Is(err, core.ErrWrongContent) {
		// A provider's cached file list may be incomplete. A missing file
		// here says nothing about another account's copy.
		return fmt.Errorf("%w: %v", errSelectionMismatch, err)
	}
	return err
}

func (p *easyDebrid) Account(ctx context.Context) (Account, error) {
	var reply struct {
		ID        json.RawMessage `json:"id"`
		PaidUntil string          `json:"paid_until"`
	}
	if err := p.do(ctx, easyDebridUser, nil, &reply); err != nil {
		return Account{}, err
	}
	id := rawID(reply.ID)
	if id == "" || id == "null" {
		return Account{}, fmt.Errorf("easydebrid: account response has no user ID: %w", ErrTransient)
	}
	if reply.PaidUntil == "" {
		return Account{User: id}, nil
	}
	expires, err := time.Parse(time.DateOnly, reply.PaidUntil)
	if err != nil {
		return Account{}, fmt.Errorf("easydebrid: invalid account expiry: %w", ErrTransient)
	}
	return Account{User: id, Expires: expires, Premium: p.opts.Now().Before(expires)}, nil
}
