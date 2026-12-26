package debrid

import (
	"context"
	"errors"
	"net"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/safefetch"
)

const (
	providerConnections   = 8
	providerDialGap       = 250 * time.Millisecond
	providerRefusalWindow = 15 * time.Second
	providerFirstBackoff  = 30 * time.Second
	providerMaxBackoff    = 5 * time.Minute
)

type providerMediaKey struct{}
type mediaRoute struct{ key, name string }

var ErrProviderMediaRefused = errors.New("media source temporarily unavailable")

type providerMediaError struct {
	Name  string
	Until time.Time
}

func (e *providerMediaError) Error() string { return ErrProviderMediaRefused.Error() }
func (e *providerMediaError) Unwrap() []error {
	return []error{ErrProviderMediaRefused, core.ErrSourceUnavailable}
}
func (e *providerMediaError) RetryAt() time.Time { return e.Until }

func ProviderMediaRefusal(err error) (name string, retryAt time.Time) {
	var refusal *providerMediaError
	if errors.As(err, &refusal) {
		return refusal.Name, refusal.Until
	}
	return "", time.Time{}
}

type providerDialState struct {
	open, requests int
	next           time.Time
	nextIdleSweep  time.Time
	paceUntil      time.Time
	edges          map[string]time.Time
	refused        map[string]time.Time
	retryAt        time.Time
	backoff        time.Duration
	probing        bool
}

type providerMediaBudget struct {
	mu             sync.Mutex
	states         map[string]*providerDialState
	changed        chan struct{}
	paused         atomic.Int64 // routes with a cooldown or a recovery probe
	requestWaiters atomic.Int64
}

func newProviderMediaBudget() *providerMediaBudget {
	return &providerMediaBudget{
		states: make(map[string]*providerDialState),
	}
}

func (e *Engine) mediaRoute(provider string) mediaRoute {
	if e.svc != nil {
		if account := e.svc.entryByID(provider); account != nil {
			return configuredMediaRoute(account.config())
		}
	}
	return mediaRoute{provider, provider}
}

func configuredMediaRoute(cfg config.DebridProvider) mediaRoute {
	// Accounts of the same service share the server's network identity.
	key := cfg.Kind
	if cfg.Kind == config.DebridDebridge {
		// Independently hosted instances have separate delivery networks.
		if base, err := url.Parse(cfg.BaseURL); err == nil && base.Host != "" {
			key += "|" + base.Host
		}
	}
	return mediaRoute{key, displayName(cfg)}
}

func (e *Engine) accountMediaRefusal(provider string) error {
	if e.providerMedia == nil || e.providerMedia.paused.Load() == 0 {
		return nil
	}
	return e.providerRefusal(e.mediaRoute(provider))
}

func (e *Engine) providerRefusal(route mediaRoute) error {
	if e.providerMedia == nil || route.key == "" || e.providerMedia.paused.Load() == 0 {
		return nil
	}
	b := e.providerMedia
	b.mu.Lock()
	defer b.mu.Unlock()
	if s := b.states[route.key]; s != nil && (e.now().Before(s.retryAt) || s.probing) {
		return s.refusal(route)
	}
	return nil
}

func (s *providerDialState) refusal(route mediaRoute) error {
	return &providerMediaError{route.name, s.retryAt}
}

func playbackReader(ctx context.Context) bool {
	return callerUrgent(ctx) && !core.IsSpeculative(ctx) && !core.IsPlaybackProbe(ctx) &&
		!core.IsReleaseHealthCheck(ctx) && !core.IsWarmExtras(ctx) && !core.IsSubtitleRead(ctx) && !isTailPrefetch(ctx)
}

func providerPlayback(ctx context.Context) bool {
	if demand, _ := ctx.Value(playheadDemandKey{}).(*atomic.Bool); demand != nil && demand.Load() {
		return true
	}
	mode, ok := ctx.Value(fetchModeKey{}).(fetchMode)
	return (!ok || mode == fetchUrgent || mode == fetchReadAhead || mode == fetchMetadata) && playbackReader(ctx)
}

func (b *providerMediaBudget) stateLocked(route mediaRoute) *providerDialState {
	s := b.states[route.key]
	if s == nil {
		s = &providerDialState{edges: make(map[string]time.Time), refused: make(map[string]time.Time)}
		b.states[route.key] = s
	}
	return s
}

func (b *providerMediaBudget) waitLocked() <-chan struct{} {
	if b.changed == nil {
		b.changed = make(chan struct{})
	}
	return b.changed
}

func (b *providerMediaBudget) signalLocked() {
	if b.changed != nil {
		close(b.changed)
		b.changed = nil
	}
}

func (e *Engine) wrapProviderDial(next dialFunc) dialFunc {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		route, _ := ctx.Value(providerMediaKey{}).(mediaRoute)
		if route.key == "" {
			return next(ctx, network, addr)
		}
		b := e.providerMedia
		b.mu.Lock()
		s := b.stateLocked(route)
		edge := strings.ToLower(safefetch.OriginalDialAddress(ctx, addr))
		proxied := safefetch.UsesProxy(ctx)
		for {
			err := ctx.Err()
			if err == nil && (e.now().Before(s.retryAt) || s.probing) {
				err = s.refusal(route)
			}
			if err != nil {
				b.mu.Unlock()
				return nil, err
			}
			now := time.Now()
			recovery := !s.retryAt.IsZero()
			paced := now.Before(s.paceUntil)
			var gap time.Duration
			if paced {
				gap = s.next.Sub(now)
			}
			// Healthy playback keeps the existing per-host policy. Background
			// connections also share a provider cap. Only refusal starts pacing.
			bypass := !recovery && !paced && ctx.Value(hedgeDialKey{}) == nil &&
				ctx.Value(speedDialKey{}) == nil && providerPlayback(ctx)
			if bypass || s.open < providerConnections && gap <= 0 {
				s.probing = recovery
				if paced {
					s.next = now.Add(providerDialGap)
				}
				if !bypass {
					s.open++
				}
				if !proxied {
					s.edges[edge] = e.now()
				}
				b.mu.Unlock()

				conn, err := next(ctx, network, addr)
				e.finishProviderDial(ctx, s, route, edge, recovery, proxied, err)
				release := func() {
					b.mu.Lock()
					s.open--
					b.signalLocked()
					b.mu.Unlock()
				}
				if err != nil {
					if !bypass {
						release()
					}
					if refusal := e.providerRefusal(route); refusal != nil {
						return nil, refusal
					}
					return nil, err
				}
				if bypass {
					return conn, nil
				}
				return &cappedConn{Conn: conn, release: release}, nil
			}
			if ctx.Value(speedDialKey{}) != nil {
				b.mu.Unlock()
				return nil, errSpeedDialBusy
			}
			sweepIdle := s.open >= providerConnections && time.Until(s.nextIdleSweep) <= 0
			if sweepIdle {
				s.nextIdleSweep = time.Now().Add(providerDialGap)
			}
			changed := b.waitLocked()
			b.mu.Unlock()
			if sweepIdle && e.limit != nil && e.limit.closeIdle != nil {
				e.limit.closeIdle()
			}
			// The timer also revisits a full pool when an in-use socket
			// becomes idle without closing.
			if gap <= 0 {
				gap = providerDialGap
			}
			timer := time.NewTimer(gap)
			select {
			case <-ctx.Done():
			case <-changed:
			case <-timer.C:
			}
			timer.Stop()
			b.mu.Lock()
		}
	}
}

func (e *Engine) finishProviderDial(ctx context.Context, s *providerDialState, route mediaRoute, edge string, recovery, proxied bool, err error) {
	b := e.providerMedia
	b.mu.Lock()
	defer b.mu.Unlock()
	if recovery {
		s.probing = false
	}
	if err == nil && !proxied {
		if !s.retryAt.IsZero() {
			b.paused.Add(-1)
		}
		s.retryAt, s.paceUntil, s.backoff = time.Time{}, time.Time{}, 0
		clear(s.refused)
		b.signalLocked()
		return
	}
	if recovery && !s.retryAt.IsZero() {
		// Resume edge rotation if the probe could not restore the route.
		// A new cooldown requires fresh refusal evidence for every edge.
		s.retryAt = time.Time{}
		b.paused.Add(-1)
		b.signalLocked()
	}
	if proxied || ctx.Err() != nil || !isConnRefused(err) || !s.retryAt.IsZero() {
		return
	}
	now := time.Now()
	s.paceUntil = now.Add(providerRefusalWindow)
	s.next = now.Add(providerDialGap)
	s.refused[edge] = e.now()

	// The ledger includes candidates we have not dialed yet. Read it
	// outside the dial lock and recheck evidence after a concurrent dial.
	b.mu.Unlock()
	known := e.knownProviderEdges(ctx, route, edge)
	b.mu.Lock()
	if ctx.Err() != nil || !s.retryAt.IsZero() || !s.allEdgesRefused(known, e.now()) {
		return
	}
	s.backoff = min(providerMaxBackoff, max(providerFirstBackoff, 2*s.backoff))
	s.retryAt = e.now().Add(s.backoff)
	b.paused.Add(1)
	b.signalLocked()
	e.log.Warn("media provider is refusing connections from this server", "provider", route.name, "retryAt", s.retryAt)
}

func (s *providerDialState) allEdgesRefused(known []string, now time.Time) bool {
	for edge, seen := range s.edges {
		if now.Sub(seen) > recentEdgeTTL {
			delete(s.edges, edge)
		}
	}
	for edge, at := range s.refused {
		if now.Sub(at) > providerRefusalWindow {
			delete(s.refused, edge)
		}
	}
	// A single refused node may still be in link rotation. Keep the
	// provider available for bounded link renewal and alternate-provider
	// recovery until distinct edges supply provider-wide evidence.
	if len(s.refused) < 2 {
		return false
	}
	for edge := range s.edges {
		if _, ok := s.refused[edge]; !ok {
			return false
		}
	}
	for _, edge := range known {
		if _, ok := s.refused[edge]; !ok {
			return false
		}
	}
	return true
}

func (e *Engine) knownProviderEdges(ctx context.Context, route mediaRoute, dialed string) []string {
	if e.svc == nil {
		return nil
	}
	// The ledger stores URL authorities. Use the dial's scheme for the
	// authorities that omit a port.
	scheme := "https://"
	if _, port, _ := net.SplitHostPort(dialed); port == "80" {
		scheme = "http://"
	}
	var edges []string
	for _, account := range e.svc.active() {
		cfg := account.config()
		if configuredMediaRoute(cfg).key != route.key {
			continue
		}
		hosts := e.recent.freshest(cfg.ID, "", nil, e.now())
		hosts = append(hosts, e.svc.knownCDNHosts(ctx, cfg.ID)...)
		for _, host := range hosts {
			if addr := dialAddr(scheme + host); addr != "" {
				edges = append(edges, strings.ToLower(addr))
			}
		}
	}
	return edges
}

func (e *Engine) admitProviderRequest(ctx context.Context) (func(), error) {
	route, _ := ctx.Value(providerMediaKey{}).(mediaRoute)
	if route.key == "" {
		return func() {}, nil
	}
	if providerPlayback(ctx) && ctx.Value(hedgeDialKey{}) == nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := e.providerRefusal(route); err != nil {
			return nil, err
		}
		return func() {}, nil
	}
	b := e.providerMedia
	for {
		b.mu.Lock()
		s := b.stateLocked(route)
		if err := ctx.Err(); err != nil {
			b.mu.Unlock()
			return nil, err
		}
		if e.now().Before(s.retryAt) || s.probing {
			err := s.refusal(route)
			b.mu.Unlock()
			return nil, err
		}
		if providerPlayback(ctx) && ctx.Value(hedgeDialKey{}) == nil {
			b.mu.Unlock()
			return func() {}, nil
		}
		if s.requests < providerConnections {
			s.requests++
			b.mu.Unlock()
			return func() {
				b.mu.Lock()
				s.requests--
				b.signalLocked()
				b.mu.Unlock()
			}, nil
		}
		b.requestWaiters.Add(1)
		changed := b.waitLocked()
		// Recheck after publishing the wait so a concurrent promotion cannot
		// miss waking us.
		playback := providerPlayback(ctx) && ctx.Value(hedgeDialKey{}) == nil
		b.mu.Unlock()
		if !playback {
			select {
			case <-ctx.Done():
			case <-changed:
			}
		}
		b.requestWaiters.Add(-1)
	}
}

// UnreachableRelease reports when none of the configured delivery services
// can currently serve a torrent. Cache hints are advisory, so a healthy
// service still gets its normal chance to serve the release.
func (s *Service) UnreachableRelease(rel core.Release) error {
	if s == nil || rel.Protocol != core.ProtocolTorrent {
		return nil
	}
	_, err := s.mediaAvailableEntries(s.active())
	return err
}

// TorrentPlaybackAvailable checks local account state without contacting providers.
func (s *Service) TorrentPlaybackAvailable() bool {
	if s == nil {
		return false
	}
	entries, _ := s.mediaAvailableEntries(s.active())
	now := s.now()
	return slices.ContainsFunc(entries, func(e *entry) bool { return e.blocked(now) == nil })
}

func (s *Service) mediaAvailableEntries(entries []*entry) ([]*entry, error) {
	var earliest error
	available := make([]*entry, 0, len(entries))
	for _, entry := range entries {
		err := s.checkMediaPaused(entry.config().ID, "")
		if errors.Is(err, ErrProviderMediaRefused) {
			if earliest == nil || core.SourceRetryAt(err).Before(core.SourceRetryAt(earliest)) {
				earliest = err
			}
			continue
		}
		available = append(available, entry)
	}
	if len(available) == 0 {
		return nil, earliest
	}
	return available, nil
}
