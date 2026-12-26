package livetv

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

type tapRedirect struct {
	url   string
	until time.Time
}

type tapRedirectObserverKey struct{}
type tapRedirectAttemptKey struct{}

const tapRedirectLifetime = 30 * time.Second

func tapRedirectExpiry(now time.Time, h http.Header) time.Time {
	if h.Get("Set-Cookie") != "" || h.Get("Vary") == "*" {
		return time.Time{}
	}
	until := now.Add(tapRedirectLifetime)
	for _, line := range h.Values("Cache-Control") {
		for _, token := range strings.Split(line, ",") {
			name, value, _ := strings.Cut(strings.TrimSpace(strings.ToLower(token)), "=")
			switch name {
			case "no-store", "no-cache":
				return time.Time{}
			case "max-age":
				seconds, err := strconv.ParseInt(strings.Trim(value, "\""), 10, 64)
				if err != nil || seconds <= 0 {
					return time.Time{}
				}
				until = minTime(until, now.Add(time.Duration(min(seconds, 30))*time.Second))
			}
		}
	}
	if expires, err := http.ParseTime(h.Get("Expires")); err == nil {
		until = minTime(until, expires)
	}
	return until
}

type cancelTapBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b cancelTapBody) Close() error {
	defer b.cancel()
	return b.ReadCloser.Close()
}

func tapRedirectConnectionRefused(res *http.Response, err error) bool {
	var status int
	var tune *TuneError
	if res != nil {
		status = res.StatusCode
	} else if errors.As(err, &tune) {
		status = tune.UpstreamStatus
	}
	switch status {
	case 429, 458, 503, 509:
		return true
	default:
		return false
	}
}

// fetchTap uses a short-lived redirect hint only for the initial request on an
// admitted static provider stream. Authentication is reconstructed by
// relayFetch for the selected origin. An invalid hint is retried through the
// panel with the grant's normal refusal accounting and the same provider slot.
func (s *Service) fetchTap(ctx context.Context, cancel context.CancelFunc, g *inputGrant, raw string, in *http.Request) (*http.Response, error) {
	var connections, reused atomic.Int32
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		connections.Add(1)
		if info.Reused {
			reused.Add(1)
		}
	}})
	redirectCache := s.tapRedirects
	var hit bool
	defer func() {
		if g.log != nil {
			g.log.Debug("live upstream connection reuse", "connections", connections.Load(), "reused", reused.Load(), "redirect_cache_hit", hit)
		}
	}()
	if redirectCache == nil || g.copyInput != nil && g.copyInput.hasManifest() || g.direct != nil || g.finite || g.policy.pluginID != "" || s.o.HTTPClient.Jar != nil {
		return s.relayFetch(ctx, cancel, g, raw, in)
	}
	_, headers, media := g.requestScope()
	key := g.rootTapKey(raw, headers, media)
	s.tapRedirectMu.Lock()
	cached, ok := redirectCache.Get(key)
	s.tapRedirectMu.Unlock()
	if ok && cached.until.After(s.o.Now()) {
		// Leave the cached endpoint its full connect budget after any cooldown.
		account, limit := s.tapSource(ctx, g)
		if account != "" {
			if err := s.inputRelay.taps.waitForProviderRelease(ctx, account, limit); err != nil {
				return nil, err
			}
		}
		hit = true
		child, stop := context.WithCancel(ctx)
		// Leave part of the upstream stage available for the panel if
		// a cached endpoint is unreachable.
		deadline := time.Now().Add(1500 * time.Millisecond)
		if upstreamDeadline, ok := ctx.Deadline(); ok {
			deadline = minTime(deadline, upstreamDeadline)
		}
		attempt := context.WithValue(child, tapRedirectAttemptKey{}, true)
		res, err := s.relayFetch(openContext{Context: attempt, deadline: deadline}, stop, g, cached.url, in)
		if err == nil && (res.StatusCode == 200 || res.StatusCode == 206) {
			res.Body = cancelTapBody{ReadCloser: res.Body, cancel: stop}
			return res, nil
		}
		s.tapRedirectMu.Lock()
		if current, ok := redirectCache.Peek(key); ok && current == cached {
			redirectCache.Remove(key)
		}
		s.tapRedirectMu.Unlock()
		var tune *TuneError
		slotRefused := account != "" && errors.As(err, &tune) && tune.UpstreamStatus == 509
		if tapRedirectConnectionRefused(res, err) && !slotRefused {
			if res != nil {
				res.Body = cancelTapBody{ReadCloser: res.Body, cancel: stop}
			} else {
				stop()
			}
			return res, err
		}
		if res != nil {
			res.Body.Close()
		}
		stop()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	var observed tapRedirect
	hops := 0
	ctx = context.WithValue(ctx, tapRedirectObserverKey{}, func(req *http.Request) {
		hops++
		if req.Response != nil {
			observed = tapRedirect{url: req.URL.String(), until: tapRedirectExpiry(s.o.Now(), req.Response.Header)}
		}
	})
	res, err := s.relayFetch(ctx, cancel, g, raw, in)
	if err == nil && (res.StatusCode == 200 || res.StatusCode == 206) && hops == 1 && observed.until.After(s.o.Now()) {
		s.tapRedirectMu.Lock()
		redirectCache.Add(key, observed)
		s.tapRedirectMu.Unlock()
	}
	return res, err
}
