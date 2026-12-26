package plugins

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/safefetch"
)

const defaultShareConnections = 2

func parseShareURL(raw string) *url.URL {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return nil
	}
	if u.Scheme == "http" {
		ip, err := netip.ParseAddr(u.Hostname())
		if err != nil || !ip.IsPrivate() || ip.Zone() != "" {
			return nil
		}
	} else if u.Scheme != "https" {
		return nil
	}
	return u
}

func withinShare(address, target *url.URL) bool {
	if address == nil || target == nil || target.User != nil ||
		!safefetch.SameOrigin(address.String(), target.String()) {
		return false
	}
	basePath, targetPath := path.Clean("/"+strings.TrimPrefix(address.Path, "/")), path.Clean("/"+strings.TrimPrefix(target.Path, "/"))
	if !safeSharePath(address) || !safeSharePath(target) {
		return false
	}
	return targetPath == basePath || strings.HasPrefix(targetPath, strings.TrimSuffix(basePath, "/")+"/")
}

func safeSharePath(u *url.URL) bool {
	escaped := strings.ToLower(u.EscapedPath())
	if strings.Contains(escaped, "%2f") || strings.Contains(u.Path, "\\") {
		return false
	}
	for _, segment := range strings.Split(u.Path, "/") {
		for depth := 0; ; depth++ {
			if segment == "." || segment == ".." || strings.ContainsAny(segment, "/\\") {
				return false
			}
			// Reject traversal or separators exposed by repeated decoding.
			decoded, err := url.PathUnescape(segment)
			if err != nil || decoded == segment {
				break
			}
			if depth == 3 {
				return false
			}
			segment = decoded
		}
	}
	return true
}

func shareConnections(setting any, fallback int) int {
	if n, ok := setting.(float64); ok && n >= 1 && n <= 6 && n == float64(int(n)) {
		return int(n)
	}
	if fallback >= 1 && fallback <= 6 {
		return fallback
	}
	return defaultShareConnections
}

// Discover shares from their schema so metadata can use the gate even before
// the plugin returns its first playable source.
func configuredShareLimits(row settingsRow, settings map[string]any) map[string]int {
	var schema map[string]any
	if json.Unmarshal(row.Schema, &schema) != nil {
		return nil
	}
	keys := make(map[string]string)
	visitSettingsFields(schema, func(key string, field map[string]any) {
		keys[key], _ = field["shareConnectionsSetting"].(string)
	})
	limits := make(map[string]int)
	for key, limitKey := range keys {
		if limitKey == "" {
			prefix, ok := strings.CutSuffix(key, "Address")
			if !ok {
				continue
			}
			limitKey = prefix + "Connections"
			if _, declared := keys[limitKey]; !declared {
				continue
			}
		}
		raw, _ := settings[key].(string)
		if address := parseShareURL(raw); address != nil {
			origin := fetchHostKey(address.String())
			limit := shareConnections(settings[limitKey], 0)
			if existing := limits[origin]; existing > 0 {
				limit = min(existing, limit)
			}
			limits[origin] = limit
		}
	}
	return limits
}

// RangeBasicAuth resolves the sign-in once at stream open. The transport adds
// it to a private request copy, after the reader's live URL permission check.
func (m *Manager) RangeBasicAuth(ctx context.Context, pluginID, rawURL string, auth core.HTTPBasicAuth, connections int, playback bool) (func(http.RoundTripper) http.RoundTripper, int, error) {
	const denied = "the file must be inside the approved share"
	h := &host{m: m, plugin: pluginID}
	record, err := h.checkSecretAccess(ctx, auth.PasswordSecret)
	if err != nil {
		return nil, 0, err
	}
	if record.Shadow {
		return nil, 0, ErrPermissionDenied
	}
	row, err := m.store.requestSettings(ctx, pluginID)
	if err != nil {
		return nil, 0, err
	}
	settings := runtimeContentSettings(record, row)
	configured, _ := settings[auth.AddressSetting].(string)
	address, target := parseShareURL(configured), parseShareURL(rawURL)
	if !withinShare(address, target) || (target.Scheme == "http" && !auth.AllowPrivateHTTP) {
		return nil, 0, fmt.Errorf("%w: %s", ErrPermissionDenied, denied)
	}
	if _, _, err := m.AuthorizeLiveStreamURL(ctx, pluginID, target); err != nil {
		return nil, 0, err
	}

	username, _ := settings[auth.UsernameSetting].(string)
	if auth.UsernameSecret != "" {
		username, err = h.SecretGet(ctx, auth.UsernameSecret)
		if err != nil {
			return nil, 0, err
		}
	}
	username = strings.TrimSpace(username)
	_, password := contentEnvironment(record.Manifest, auth.PasswordSecret)
	if password == "" {
		password, err = h.secretFromSettings(ctx, auth.PasswordSecret, row)
		if err != nil {
			return nil, 0, err
		}
	}
	if username == "" || strings.Contains(username, ":") || password == "" {
		return nil, 0, fmt.Errorf("%w: check the share username and password", ErrUnavailable)
	}
	origin := fetchHostKey(address.String())
	limitFrom := func(row settingsRow, settings map[string]any) int {
		if limit := configuredShareLimits(row, settings)[origin]; limit > 0 {
			return limit
		}
		return shareConnections(nil, connections)
	}
	limit := limitFrom(row, settings)

	return func(base http.RoundTripper) http.RoundTripper {
		return shareHTTPTransport{
			base: base, limiter: &m.shareRequests, plugin: pluginID,
			playback: playback, username: username, password: password,
			currentLimit: func(ctx context.Context, target *url.URL) (int, error) {
				if !withinShare(address, target) {
					return 0, fmt.Errorf("%w: %s", safefetch.ErrBlocked, denied)
				}
				currentRecord, err := h.checkSecretAccess(ctx, auth.PasswordSecret)
				if err != nil {
					return 0, fmt.Errorf("%w: %w", safefetch.ErrBlocked, err)
				}
				if currentRecord.Shadow {
					return 0, fmt.Errorf("%w: %w", safefetch.ErrBlocked, ErrPermissionDenied)
				}
				if auth.UsernameSecret != "" {
					if _, err := h.checkSecretAccess(ctx, auth.UsernameSecret); err != nil {
						return 0, fmt.Errorf("%w: %w", safefetch.ErrBlocked, err)
					}
				}
				row, err := m.store.requestSettings(ctx, pluginID)
				if err != nil {
					return 0, err
				}
				settings := runtimeContentSettings(currentRecord, row)
				current, _ := settings[auth.AddressSetting].(string)
				if !withinShare(parseShareURL(current), target) {
					return 0, fmt.Errorf("%w: %s", safefetch.ErrBlocked, denied)
				}
				return limitFrom(row, settings), nil
			},
		}
	}, limit, nil
}

type shareHTTPTransport struct {
	base         http.RoundTripper
	limiter      *shareRequestLimiter
	plugin       string
	limits       map[string]int
	playback     bool
	username     string
	password     string
	currentLimit func(context.Context, *url.URL) (int, error)
}

func (t shareHTTPTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rawURL := req.URL.String()
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	origin := fetchHostKey(rawURL)
	limit := t.limits[origin]
	if t.currentLimit != nil {
		var err error
		limit, err = t.currentLimit(req.Context(), req.URL)
		if err != nil {
			return nil, err
		}
	}
	if limit == 0 {
		return base.RoundTrip(req)
	}
	release, err := t.limiter.acquire(req.Context(), shareRequestKey{t.plugin, origin}, limit, t.playback)
	if err != nil {
		return nil, err
	}
	ctx := req.Context()
	if t.currentLimit != nil && req.URL.Scheme == "http" {
		ctx = safefetch.WithPrivateHTTPDirect(ctx)
	}
	wire := req.Clone(ctx)
	// A share may count idle HTTP/1 connections against its allowance.
	wire.Close = true
	if t.currentLimit != nil {
		wire.SetBasicAuth(t.username, t.password)
	}
	resp, err := base.RoundTrip(wire)
	if err != nil {
		release()
		return nil, err
	}
	// The range reader can reuse response request headers for a strong ETag.
	// Return the caller's headers without the sign-in added to the wire copy.
	if t.currentLimit != nil {
		resp.Request = req
	}
	if resp.Body == nil {
		release()
	} else {
		resp.Body = &releaseOnCloseReadCloser{ReadCloser: resp.Body, release: release}
	}
	return resp, nil
}

type shareRequestKey struct {
	plugin string
	origin string
}

type shareRequestLimiter struct {
	mu    sync.Mutex
	gates map[shareRequestKey]*shareRequestGate
}

type shareRequestGate struct {
	active          int
	playbackWaiting int
	limits          [7]int
	changed         chan struct{}
}

func (l *shareRequestLimiter) acquire(ctx context.Context, key shareRequestKey, limit int, playback bool) (func(), error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.gates == nil {
		l.gates = make(map[shareRequestKey]*shareRequestGate)
	}
	gate := l.gates[key]
	if gate == nil {
		gate = &shareRequestGate{changed: make(chan struct{})}
		l.gates[key] = gate
	}
	gate.limits[limit]++
	if playback {
		gate.playbackWaiting++
	}
	defer func() {
		if playback {
			gate.playbackWaiting--
			gate.signal()
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			l.drop(key, gate, limit)
			return nil, err
		}
		// A settings change can leave requests from both limits in flight.
		// Use the lowest live limit until the older requests drain.
		capacity := 1
		for gate.limits[capacity] == 0 {
			capacity++
		}
		if gate.active < capacity && (playback || gate.playbackWaiting == 0) {
			gate.active++
			return func() {
				l.mu.Lock()
				defer l.mu.Unlock()
				gate.active--
				l.drop(key, gate, limit)
			}, nil
		}
		changed := gate.changed
		l.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
		}
		l.mu.Lock()
	}
}

func (l *shareRequestLimiter) drop(key shareRequestKey, gate *shareRequestGate, limit int) {
	gate.limits[limit]--
	gate.signal()
	for _, count := range gate.limits {
		if count > 0 {
			return
		}
	}
	delete(l.gates, key)
}

func (g *shareRequestGate) signal() {
	close(g.changed)
	g.changed = make(chan struct{})
}
