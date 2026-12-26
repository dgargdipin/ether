package debrid

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// The Debrider-only lookup serves cached files without starting a task.
// /link/generate can create a task even across a preceding cache hit.
// https://dave-1068841.docs.buildwithfern.com/debrider-api-documentation
const (
	debriderBase    = "https://debrider.app/api/v1"
	debriderLookup  = "/link/dlookup"
	debriderAccount = "/account"
	debriderPath    = "/d1/hash:"
)

func debriderMediaRefused(status int) bool {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusGone, http.StatusTooManyRequests:
		return true
	}
	return status >= 500
}

// debriderMediaClient adds the credential to the first HTTPS request for
// the documented media origin and route. net/http would otherwise send
// that URL as the Referer to a downstream CDN.
func debriderMediaClient(base *http.Client, req *http.Request, key string) (*http.Client, error) {
	if _, _, ok := debriderMediaFile(req.URL.Path); !ok || !debriderMediaOrigin(req.URL) ||
		req.URL.RawQuery != "" || req.URL.ForceQuery || key == "" {
		return nil, fmt.Errorf("debrider: invalid authenticated media route: %w", ErrTransient)
	}
	client := *base
	next := client.Transport
	if next == nil {
		next = defaultMediaTransport
	}
	client.Transport = providerRedirectTransport{next: next, key: key, tokenTarget: req.URL.String(), debrider: true}
	previous := base.CheckRedirect
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		decoded, err := url.QueryUnescape(next.URL.RawQuery)
		if len(via) >= 10 || next.URL.Scheme != "https" || next.URL.User != nil || err != nil ||
			strings.Contains(next.URL.String(), key) || strings.Contains(next.URL.Path, key) || strings.Contains(decoded, key) {
			return http.ErrUseLastResponse
		}
		next.Header.Del("Referer")
		*next = *next.WithContext(context.WithValue(next.Context(), providerMediaRedirectKey{}, true))
		if previous != nil {
			return previous(next, via)
		}
		return nil
	}
	return &client, nil
}

type debrider struct {
	api  *accountPacer
	key  string
	opts ProviderOptions
}

func newDebrider(key string, opts ProviderOptions) *debrider {
	opts = opts.withDefaults(debriderBase)
	return &debrider{api: opts.paces.forAccount(config.DebridDebrider, key, opts.Now), key: key, opts: opts}
}

func (p *debrider) Kind() string                                 { return config.DebridDebrider }
func (p *debrider) apiAccount() *accountPacer                    { return p.api }
func (p *debrider) supportsBackgroundCacheOnly() bool            { return true }
func (p *debrider) Find(context.Context, string) (string, error) { return "", ErrUnsupported }
func (p *debrider) Remove(context.Context, string) error         { return ErrUnsupported }

type debriderCachedResult struct {
	Cached *bool `json:"cached"`
	Files  []struct {
		Name string `json:"name"`
		Size *int64 `json:"size"`
		URL  string `json:"download_link"`
	} `json:"files"`
}

// fileList binds the entire ordered result to the hash in the documented
// media paths. No usable part of an ambiguous row is published.
func (p *debrider) fileList(row debriderCachedResult) (string, []File) {
	files := make([]File, 0, len(row.Files))
	seen := make(map[string]bool, len(row.Files))
	var hash string
	for _, raw := range row.Files {
		u, err := url.Parse(raw.URL)
		if err != nil || !debriderMediaOrigin(u) {
			return "", nil
		}
		h, name, ok := debriderMediaFile(u.Path)
		if !ok || (hash != "" && h != hash) || seen[name] || raw.Size == nil || *raw.Size < 0 ||
			(raw.Name != name && raw.Name != path.Base(name)) || strings.Contains(u.Path, p.key) {
			return "", nil
		}
		q, err := url.ParseQuery(u.RawQuery)
		if err != nil || len(q) != 1 || len(q["api_key"]) != 1 || q.Get("api_key") != p.key {
			return "", nil
		}
		// Keep the reusable location and apply the current credential only on
		// the server's first media request.
		u.RawQuery, u.ForceQuery = "", false
		files = append(files, File{ID: name, Path: name, Size: *raw.Size, Link: u.String()})
		hash, seen[name] = h, true
	}
	return hash, files
}

func debriderMediaOrigin(u *url.URL) bool {
	return u.Scheme == "https" && u.Host == "debrider.app" && u.User == nil && u.Fragment == ""
}

func debriderMediaFile(mediaPath string) (hash, name string, ok bool) {
	rest, prefix := strings.CutPrefix(mediaPath, debriderPath)
	hash, name, slash := strings.Cut(rest, "/")
	return hash, name, prefix && slash && len(hash) == 40 && normalizeBareHash(hash) == hash && validDebridFilePath(name)
}

func (p *debrider) lookup(ctx context.Context, hashes []string) (map[string]CacheVerdict, error) {
	out := make(map[string]CacheVerdict, len(hashes))
	for batch := range slices.Chunk(validLookupHashes(hashes), 20) {
		requested := make(map[string][]string, len(batch))
		input := make([]string, 0, len(batch))
		for _, raw := range batch {
			h := normalizeBareHash(raw)
			if len(requested[h]) == 0 {
				input = append(input, h)
			}
			requested[h] = append(requested[h], raw)
		}
		request := struct {
			Data []string `json:"data"`
		}{Data: input}
		var reply struct {
			Result []debriderCachedResult `json:"result"`
		}
		if err := readDebridJSON(ctx, p.api, p.opts, p.key, debriderLookup, request, &reply); err != nil {
			return nil, err
		}
		if len(reply.Result) != len(input) {
			return nil, fmt.Errorf("debrider: cache response count does not match request: %w", ErrTransient)
		}
		if len(input) == 1 && reply.Result[0].Cached != nil && !*reply.Result[0].Cached && len(reply.Result[0].Files) == 0 {
			for _, raw := range batch {
				out[raw] = CacheVerdict{State: CacheNotCached, TTL: -1}
			}
			continue
		}
		seen := make(map[string]bool, len(batch))
		for _, row := range reply.Result {
			if row.Cached == nil || !*row.Cached {
				// The API does not document batch ordering or return an
				// identity with a miss. Leave those rows unknown.
				continue
			}
			h, files := p.fileList(row)
			for _, raw := range requested[h] {
				if seen[h] {
					delete(out, raw)
				} else {
					out[raw] = CacheVerdict{State: CacheCached, Files: files, TTL: -1}
				}
			}
			seen[h] = true
		}
	}
	return out, nil
}

func (p *debrider) CheckCached(ctx context.Context, hashes []string) (map[string]bool, error) {
	verdicts, err := p.lookup(ctx, hashes)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(verdicts))
	for h, v := range verdicts {
		out[h] = v.State == CacheCached
	}
	return out, nil
}

func (p *debrider) checkCachedFiles(ctx context.Context, hashes []string) (map[string]CacheVerdict, error) {
	verdicts, err := p.lookup(ctx, hashes)
	for _, v := range verdicts {
		for i := range v.Files {
			v.Files[i].Link = ""
		}
	}
	return verdicts, err
}

func (p *debrider) lookupFiles(ctx context.Context, hash string) ([]File, error) {
	hash = strings.ToLower(strings.TrimSpace(hash))
	if normalizeBareHash(hash) == "" {
		return nil, fmt.Errorf("debrider: invalid v1 info hash: %w", ErrTransient)
	}
	verdicts, err := p.lookup(ctx, []string{hash})
	if err != nil {
		return nil, err
	}
	v := verdicts[hash]
	if v.State == CacheNotCached {
		return nil, core.ErrNotCached
	}
	if len(v.Files) == 0 {
		return nil, fmt.Errorf("debrider: no identified cached file list: %w", ErrTransient)
	}
	return v.Files, nil
}

func (p *debrider) cachedFiles(ctx context.Context, hash string) ([]File, error) {
	files, err := p.lookupFiles(ctx, hash)
	for i := range files {
		files[i].Link = ""
	}
	return files, err
}

func (p *debrider) Acquire(ctx context.Context, req AcquireRequest) (*Acquired, error) {
	files, err := p.lookupFiles(ctx, req.InfoHash)
	if err != nil {
		return nil, wrapPrivateNotCached(req.Private, err)
	}
	chosen, err := req.Choose(files)
	if err != nil {
		return nil, cachedPlaybackSelectionError(err)
	}
	dl := p.directLink(chosen)
	chosen.Link = ""
	return &Acquired{File: chosen, direct: &dl}, nil
}

func (p *debrider) Link(ctx context.Context, h Handle) (DirectLink, error) {
	files, err := p.lookupFiles(ctx, h.InfoHash)
	if err != nil {
		return DirectLink{}, err
	}
	for _, f := range files {
		if f.Path == h.Path && f.Size > 0 && f.Size == h.Size {
			return p.directLink(f), nil
		}
	}
	return DirectLink{}, fmt.Errorf("debrider: no link for the selected file: %w", ErrTransient)
}

func (p *debrider) directLink(f File) DirectLink {
	expires := p.opts.Now().Add(cachedDebridLinkTTL)
	return DirectLink{URL: f.Link, Size: f.Size, Expires: expires, refreshAt: shortLinkRefresh(expires, cachedDebridLinkTTL)}
}

func (p *debrider) Account(ctx context.Context) (Account, error) {
	var reply struct {
		ID           string `json:"id"`
		Subscription struct {
			Status string `json:"status"`
		} `json:"subscription"`
	}
	if err := readDebridJSON(ctx, p.api, p.opts, p.key, debriderAccount, nil, &reply); err != nil {
		return Account{}, err
	}
	if strings.TrimSpace(reply.ID) == "" {
		return Account{}, fmt.Errorf("debrider: account response has no user ID: %w", ErrTransient)
	}
	// Their trial plan explicitly includes API access.
	active := reply.Subscription.Status == "active" || reply.Subscription.Status == "trialing"
	return Account{User: reply.ID, Premium: active}, nil
}
