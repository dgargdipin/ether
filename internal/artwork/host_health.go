package artwork

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/safefetch"
	"github.com/braedonsaunders/ether/internal/textclip"
)

// hostFailingWindow is the time a failure stays visible without another fetch.
const hostFailingWindow = 30 * time.Minute
const maxHealthHosts = 32

// HostHealth describes a failing image host for the console's Health card.
type HostHealth struct {
	Plugin      string    `json:"plugin,omitempty"`
	Host        string    `json:"host"`
	Failures    int       `json:"failures"`
	LastError   string    `json:"lastError"`
	LastFailure time.Time `json:"lastFailure"`
	Loopback    string    `json:"loopback,omitempty"`
}

type originHealth struct {
	// Healthy fetches only check membership. Updates and snapshots take
	// this separate lock, which never protects image caches or network I/O.
	failing sync.Map // hostHealthKey -> *HostHealth, fields guarded by mu
	mu      sync.Mutex
	count   int
}

type remoteSourceKey struct{}

// WithRemoteSource labels a feed-supplied artwork fetch for diagnostics.
func WithRemoteSource(ctx context.Context, source string) context.Context {
	if source == "" {
		return ctx
	}
	return context.WithValue(ctx, remoteSourceKey{}, source)
}

func remoteSource(ctx context.Context) string {
	source, _ := ctx.Value(remoteSourceKey{}).(string)
	return source
}

type hostHealthKey struct {
	host, plugin string
}

func (im *Images) noteHost(ctx context.Context, host string, res fetchResult) {
	im.noteScopedHost(ctx, host, "", res)
}

func (im *Images) noteScopedHost(ctx context.Context, host, plugin string, res fetchResult) {
	if host == "" || len(host) > 261 || res.hostPaused || ctx.Err() != nil ||
		errors.Is(res.err, errPluginArtworkDenied) || (plugin != "" && errors.Is(res.err, safefetch.ErrBlocked)) {
		return
	}
	state := &im.hostHealth
	key := hostHealthKey{host, plugin}
	if res.status != 0 {
		if _, tracked := state.failing.Load(key); !tracked {
			return
		}
		state.mu.Lock()
		_, recovered := state.failing.LoadAndDelete(key)
		if recovered {
			state.count--
		}
		state.mu.Unlock()
		if recovered {
			im.log.Info("artwork: image host reachable again", "host", host, "plugin", plugin)
		}
		return
	}

	var errText string
	if res.err != nil {
		errText = res.err.Error()
		if len(errText) > 512 {
			errText = strings.Clone(textclip.Bytes(errText, 512))
		}
	}
	loop := loopbackDial(res.err)
	state.mu.Lock()
	now := im.now()
	entry, tracked := state.failing.Load(key)
	if !tracked {
		if state.count == maxHealthHosts {
			state.evictOldestLocked()
		}
		key.host = strings.Clone(host)
		entry = &HostHealth{Host: key.host, Plugin: plugin}
		state.failing.Store(key, entry)
		state.count++
	}
	h := entry.(*HostHealth)
	started := !tracked || now.Sub(h.LastFailure) > hostFailingWindow
	if started {
		h.Failures = 0
	}
	h.Failures++
	h.LastFailure, h.LastError, h.Loopback = now, errText, loop
	state.mu.Unlock()
	if started {
		message := "artwork: image host unreachable"
		if errors.Is(res.err, safefetch.ErrBlocked) {
			message = "Remote artwork origin blocked by network safety policy"
			if source := remoteSource(ctx); source != "" {
				im.log.Warn(message, "host", host, "err", errText, "loopback", loop, "source", source)
				return
			}
		}
		im.log.Warn(message, "host", host, "err", errText, "loopback", loop, "plugin", plugin)
	}
}

func (s *originHealth) evictOldestLocked() {
	var oldest *HostHealth
	s.failing.Range(func(_, value any) bool {
		h := value.(*HostHealth)
		if oldest == nil || h.LastFailure.Before(oldest.LastFailure) {
			oldest = h
		}
		return true
	})
	s.failing.Delete(hostHealthKey{oldest.Host, oldest.Plugin})
	s.count--
}

// FailingHosts lists hosts with consecutive failures, newest failure first.
func (im *Images) FailingHosts() []HostHealth {
	out := []HostHealth{}
	if im == nil {
		return out
	}
	state := &im.hostHealth
	state.mu.Lock()
	now := im.now()
	state.failing.Range(func(_, value any) bool {
		h := value.(*HostHealth)
		if now.Sub(h.LastFailure) <= hostFailingWindow {
			out = append(out, *h)
		}
		return true
	})
	state.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].LastFailure.After(out[j].LastFailure) })
	return out
}

// loopbackDial reports a loopback or unspecified destination, including a
// guarded DNS answer refused before any connection attempt.
func loopbackDial(err error) string {
	var blocked *safefetch.BlockedAddressError
	if errors.As(err, &blocked) {
		if ip := blocked.Addr.Unmap(); ip.IsLoopback() || ip.IsUnspecified() {
			return ip.String()
		}
		return ""
	}
	var op *net.OpError
	if !errors.As(err, &op) || op.Op != "dial" || op.Addr == nil {
		return ""
	}
	ap, perr := netip.ParseAddrPort(op.Addr.String())
	if perr != nil {
		return ""
	}
	if a := ap.Addr().Unmap(); a.IsLoopback() || a.IsUnspecified() {
		return a.String()
	}
	return ""
}
