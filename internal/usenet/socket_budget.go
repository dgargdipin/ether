package usenet

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

type providerAccount struct {
	host, username string
	port           int
}

func accountFor(cfg config.UsenetProvider) providerAccount {
	port := cfg.Port
	if port == 0 {
		port = 119
		if cfg.TLS {
			port = 563
		}
	}
	return providerAccount{strings.TrimSuffix(strings.ToLower(cfg.Host), "."), cfg.Username, port}
}

// socketBudget tracks account usage across pool generations. A reservation starts before
// TCP dial and ends after the underlying socket closes, including losing
// address races, failed handshakes and an old pool's asynchronous QUITs.
type socketBudget struct {
	mu     sync.Mutex
	open   map[socketOwner]int
	wake   chan struct{}
	recent []socketClose
	// closed lists the newest sockets released after the server admitted
	// them, numbered by closeSeq. Pools on the same account take the ones
	// they did not close as ghosts (see otherPoolSocketsLocked), however
	// long ago they closed.
	closed   []closedSocket
	closeSeq uint64

	bodyMu   sync.Mutex
	bodyWake chan struct{}
}

func (b *socketBudget) bodyCapacityWake() <-chan struct{} {
	b.bodyMu.Lock()
	defer b.bodyMu.Unlock()
	if b.bodyWake == nil {
		b.bodyWake = make(chan struct{})
	}
	return b.bodyWake
}

func (b *socketBudget) signalBodyCapacity() {
	b.bodyMu.Lock()
	if b.bodyWake != nil {
		close(b.bodyWake)
		b.bodyWake = nil
	}
	b.bodyMu.Unlock()
}

type socketOwner struct {
	pool, providerID string
	account          providerAccount
}

func (o socketOwner) sharesCapacity(other socketOwner) bool {
	return o.account == other.account || (o.providerID != "" && o.providerID == other.providerID)
}

type socketClose struct {
	owner socketOwner
	until time.Time
}

type closedSocket struct {
	owner socketOwner
	seq   uint64
}

// maxClosedSockets bounds socketBudget.closed. A pool never holds more ghosts
// than its size, so older closes could not change a decision.
const maxClosedSockets = 256

func (b *socketBudget) prune(now time.Time) {
	n := 0
	for _, c := range b.recent {
		if now.Before(c.until) {
			b.recent[n] = c
			n++
		}
	}
	clear(b.recent[n:])
	b.recent = b.recent[:n]
}

// A local admission decision says nothing about the provider or address family.
func socketAdmissionError(err error) bool {
	return errors.Is(err, errAtLimit) || errors.Is(err, ErrPoolClosed) || errors.Is(err, errIdleAvailable)
}

type socketDialPolicy struct {
	hedge, wakeIdle bool
	// opened, when set, records that this dial got a socket from the
	// network: the server has admitted it unless it refuses the greeting.
	opened *atomic.Bool
}

// admitted reports whether a dial that failed with err leaves behind a socket
// the server admitted, and may still count until it tears it down. A
// capacity refusal is a socket the server turned away.
func (d socketDialPolicy) admitted(err error) bool {
	return d.opened != nil && d.opened.Load() && !errors.Is(err, ErrConnectionLimit)
}

type socketDialPolicyKey struct{}

func (p *pool) boundedDial(dial func(context.Context, string, string) (net.Conn, error)) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		policy, _ := ctx.Value(socketDialPolicyKey{}).(socketDialPolicy)
		if err := p.waitSocket(ctx, policy, true); err != nil {
			return nil, err
		}
		c, err := dial(ctx, network, addr)
		if err != nil {
			p.sockets.release(p.socketOwner, 0)
			return nil, err
		}
		if policy.opened != nil {
			policy.opened.Store(true)
		}
		return &budgetedSocket{Conn: c, release: func() {
			p.sockets.release(p.socketOwner, p.o.limits.teardownGrace)
		}}, nil
	}
}

func (p *pool) waitSocket(ctx context.Context, policy socketDialPolicy, reserve bool) error {
	b := p.sockets
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		p.mu.Lock()
		b.mu.Lock()
		if p.ctx.Err() != nil {
			b.mu.Unlock()
			p.mu.Unlock()
			return ErrPoolClosed
		}
		now := time.Now()
		b.prune(now)
		used := 0
		for owner, count := range b.open {
			if p.socketOwner.sharesCapacity(owner) {
				used += count
			}
		}
		var until time.Time
		for _, c := range b.recent {
			// Within a pool, limit.go already handles server-side
			// teardown. Keep that policy while carrying its grace
			// period over to replacement pools.
			if c.owner.pool != p.key && p.socketOwner.sharesCapacity(c.owner) {
				used++
				if until.IsZero() || c.until.Before(until) {
					until = c.until
				}
			}
		}
		if used < p.effectiveLocked() {
			if reserve {
				if b.open == nil {
					b.open = make(map[socketOwner]int)
				}
				b.open[p.socketOwner]++
			}
			b.mu.Unlock()
			p.mu.Unlock()
			return nil
		}
		if policy.hedge {
			b.mu.Unlock()
			p.mu.Unlock()
			return errAtLimit
		}
		var idle <-chan struct{}
		if policy.wakeIdle {
			if len(p.idle) > 0 {
				b.mu.Unlock()
				p.mu.Unlock()
				return errIdleAvailable
			}
			idle = p.idleWake
		}
		if b.wake == nil {
			b.wake = make(chan struct{})
		}
		wake := b.wake
		b.mu.Unlock()
		p.mu.Unlock()
		var timer *time.Timer
		var expired <-chan time.Time
		if !until.IsZero() {
			timer = time.NewTimer(time.Until(until))
			expired = timer.C
		}
		select {
		case <-wake:
		case <-expired:
		case <-idle:
		case <-ctx.Done():
		case <-p.ctx.Done():
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

func (b *socketBudget) signalLocked() {
	if b.wake != nil {
		close(b.wake)
		b.wake = nil
	}
}

func (b *socketBudget) release(owner socketOwner, grace time.Duration) {
	b.mu.Lock()
	b.open[owner]--
	if b.open[owner] == 0 {
		delete(b.open, owner)
	}
	if grace > 0 { // a socket was opened, not only reserved
		now := time.Now()
		b.prune(now)
		b.recent = append(b.recent, socketClose{owner, now.Add(grace)})
		if len(b.closed) >= maxClosedSockets {
			n := copy(b.closed, b.closed[1:])
			b.closed = b.closed[:n]
		}
		b.closeSeq++
		b.closed = append(b.closed, closedSocket{owner, b.closeSeq})
	}
	b.signalLocked()
	b.mu.Unlock()
}

type budgetedSocket struct {
	net.Conn
	release func()
	once    sync.Once
	err     error
}

func (c *budgetedSocket) Close() error {
	c.once.Do(func() {
		c.err = c.Conn.Close()
		c.release()
	})
	return c.err
}
