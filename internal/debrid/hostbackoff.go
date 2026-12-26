package debrid

import (
	"context"
	"log/slog"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/sockerr"
)

// Per-host backoff after connection failures. A busy debrid edge node that
// keeps failing to connect or handshake gets fewer, spaced attempts instead
// of a fresh burst from every player read; other hosts are unaffected.
const (
	hostBackoffBase = 500 * time.Millisecond
	hostBackoffMax  = 30 * time.Second
	// hostDownAfter consecutive failures within hostDownTTL mark a host as
	// down: a replacement link on it is not a new route (issue #396).
	hostDownAfter = 2
	hostDownTTL   = 2 * time.Minute
)

type hostBackoff struct {
	base, max time.Duration
	now       func() time.Time
	log       *slog.Logger

	mu    sync.Mutex
	hosts map[string]*hostBackoffState
}

type hostBackoffState struct {
	steps    int       // how often the pause has grown
	grown    time.Time // when it last did
	failures int
	until    time.Time
	last     time.Time // latest failure
	// recovered is made by the first request that waits and closed when the
	// host has answered again.
	recovered chan struct{}
}

func newHostBackoff(log *slog.Logger) *hostBackoff {
	return &hostBackoff{base: hostBackoffBase, max: hostBackoffMax, now: time.Now, log: log, hosts: map[string]*hostBackoffState{}}
}

// delay is min(max, base * 2^(n-1)) at step n.
func (b *hostBackoff) delay(n int) time.Duration {
	if n <= 0 || b.base <= 0 {
		return 0
	}
	d := b.base
	for i := 1; i < n && d < b.max; i++ {
		d *= 2
	}
	return min(d, b.max)
}

// wait blocks until host's backoff has passed, another request to it has
// succeeded, or ctx ends.
func (b *hostBackoff) wait(ctx context.Context, host string) error {
	b.mu.Lock()
	st := b.hosts[host]
	var d time.Duration
	var recovered chan struct{}
	if st != nil {
		if d = st.until.Sub(b.now()); d > 0 && st.recovered == nil {
			st.recovered = make(chan struct{})
		}
		recovered = st.recovered
	}
	b.mu.Unlock()
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-recovered:
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

// failure records one connect/TLS/transport failure to host, of a request that
// began at began. The pause grows only if the request began after it last grew:
// requests that fail side by side tell the same thing once.
func (b *hostBackoff) failure(host string, began time.Time) {
	b.mu.Lock()
	st := b.hosts[host]
	if st == nil {
		st = &hostBackoffState{}
		b.hosts[host] = st
	}
	st.failures++
	st.last = b.now()
	if st.steps == 0 || began.After(st.grown) {
		st.steps++
		st.grown = st.last
	}
	d := b.delay(st.steps)
	st.until = st.last.Add(d)
	first := st.failures == 1
	b.mu.Unlock()
	if first && b.log != nil {
		b.log.Warn("debrid host backing off", "host", host, "wait", d)
	}
}

// down reports a host that failed hostDownAfter times in a row, most
// recently within hostDownTTL, with no success since.
func (b *hostBackoff) down(host string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	st := b.hosts[host]
	return st != nil && st.failures >= hostDownAfter && b.now().Sub(st.last) < hostDownTTL
}

// success clears host's backoff and releases the requests that wait for it.
func (b *hostBackoff) success(host string) {
	b.mu.Lock()
	st := b.hosts[host]
	delete(b.hosts, host)
	if st != nil && st.recovered != nil {
		close(st.recovered)
	}
	b.mu.Unlock()
	if st != nil && b.log != nil {
		b.log.Info("debrid host recovered", "host", host, "failures", st.failures)
	}
}

// isConnReset reports a connection the peer reset. The text fallback covers
// errors that carry no errno (stringified transport errors).
func isConnReset(err error) bool {
	if err == nil {
		return false
	}
	if sockerr.IsConnReset(err) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "connection reset") || strings.Contains(msg, "forcibly closed")
}

// isConnRefused reports a refusal by errno (POSIX or Winsock) or, for errors
// without one, by text.
func isConnRefused(err error) bool {
	return sockerr.IsConnRefused(err) || (err != nil && strings.Contains(strings.ToLower(err.Error()), "connection refused"))
}

// urlHost is the host key the backoff records for a URL (as req.URL.Host).
func urlHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Host
}

// dialAddr is the host:port the transport dials for a URL (no proxy), the
// key connCap counts under.
func dialAddr(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	port := u.Port()
	if port == "" {
		port = "80"
		if strings.EqualFold(u.Scheme, "https") {
			port = "443"
		}
	}
	return net.JoinHostPort(u.Hostname(), port)
}
