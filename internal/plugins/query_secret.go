package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/safefetch"
)

const querySecretKey = core.PluginQuerySecretKey

var querySecretName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)
var errQuerySecret = errors.New("plugins: request sign-in unavailable")

// HasQuerySecret identifies a host-only query reference on a serialized URL.
func HasQuerySecret(raw string) bool {
	return core.HasPluginQuerySecret(raw)
}

// QuerySecretTransport expands the reference only at the outbound request.
// Callers retain the original URL for caches, diagnostics and responses.
func (m *Manager) QuerySecretTransport(pluginID string, base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return querySecretTransport{host: &host{m: m, plugin: pluginID}, base: base}
}

type querySecretTransport struct {
	host *host
	base http.RoundTripper
}

type querySecretCredential struct {
	Origin string            `json:"origin"`
	Query  map[string]string `json:"query"`
}

func validQuerySecretURL(u *url.URL) bool {
	return u != nil && (u.Scheme == "http" || u.Scheme == "https") &&
		u.Opaque == "" && u.Hostname() != "" && u.User == nil
}

func (h *host) queryWithSecret(ctx context.Context, target *url.URL) (url.Values, error) {
	if h.m == nil || !validQuerySecretURL(target) {
		return nil, errQuerySecret
	}
	q, err := url.ParseQuery(target.RawQuery)
	if err != nil {
		return nil, errQuerySecret
	}
	names := q[querySecretKey]
	if len(names) != 1 || !querySecretName.MatchString(names[0]) {
		return nil, errQuerySecret
	}
	if err := h.allowNetworkURL(ctx, target); err != nil {
		return nil, err
	}
	secret, err := h.SecretGet(ctx, names[0])
	if err != nil {
		return nil, errQuerySecret
	}
	var credential querySecretCredential
	if json.Unmarshal([]byte(secret), &credential) != nil {
		return nil, errQuerySecret
	}
	origin, err := url.Parse(credential.Origin)
	if err != nil || !validQuerySecretURL(origin) ||
		!safefetch.SameOrigin(credential.Origin, target.String()) ||
		len(credential.Query) == 0 || len(credential.Query) > 16 {
		return nil, errQuerySecret
	}
	q.Del(querySecretKey)
	for name, value := range credential.Query {
		if !querySecretName.MatchString(name) || name == querySecretKey || q.Has(name) {
			return nil, errQuerySecret
		}
		q.Set(name, value)
	}
	return q, nil
}

func (t querySecretTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL == nil || !HasQuerySecret(req.URL.String()) {
		return t.base.RoundTrip(req)
	}
	ctx := req.Context()
	q, err := t.host.queryWithSecret(ctx, req.URL)
	if err != nil {
		return nil, err
	}
	wire := req.Clone(ctx)
	wire.Header.Del("Referer")
	wire.URL.RawQuery = q.Encode()
	resp, err := t.base.RoundTrip(wire)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, safefetch.ErrBlocked) {
			return nil, fmt.Errorf("%w: %w", errQuerySecret, safefetch.ErrBlocked)
		}
		return nil, errQuerySecret
	}
	// A redirect can reflect the query into Location or a subsequent request.
	if resp.StatusCode >= 300 && resp.StatusCode < 400 && resp.StatusCode != http.StatusNotModified {
		if resp.Body != nil {
			resp.Body.Close()
		}
		return nil, errQuerySecret
	}
	resp.Request = req
	resp.Header.Del("Location")
	resp.Header.Del("Content-Location")
	resp.Header.Del("Set-Cookie")
	return resp, nil
}
